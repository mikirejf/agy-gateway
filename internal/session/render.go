package session

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/openai"
)

// fingerprint identifies a message by what the model saw, so a client's
// echo of an earlier response matches what the gateway recorded. Tool call
// ids are left out: some clients (Droid) replace the ids the gateway issued
// with their own.
func fingerprint(m openai.Message) string {
	h := sha256.New()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(m.Role)
	write(strings.TrimSpace(m.Content.Text()))
	for _, p := range m.Content.Parts {
		if p.ImageURL != nil {
			sum := sha256.Sum256([]byte(p.ImageURL.URL))
			write(hex.EncodeToString(sum[:]))
		}
	}
	for _, tc := range m.ToolCalls {
		write(tc.Function.Name)
		write(canonicalJSON(tc.Function.Arguments))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fingerprints(msgs []openai.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = fingerprint(m)
	}
	return out
}

// canonicalJSON re-encodes a JSON value with sorted keys; invalid input is
// returned trimmed.
func canonicalJSON(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

// toolsKey identifies a tool set independent of declaration order.
func toolsKey(tools []openai.Tool) string {
	if len(tools) == 0 {
		return ""
	}
	parts := make([]string, len(tools))
	for i, t := range tools {
		parts[i] = t.Function.Name + "\x00" + t.Function.Description + "\x00" + canonicalJSON(string(t.Function.Parameters))
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x01")))
	return hex.EncodeToString(sum[:])
}

// systemText joins system and developer messages for the runtime's system
// prompt extension.
func systemText(msgs []openai.Message) string {
	var parts []string
	for _, m := range msgs {
		if m.Role == "system" || m.Role == "developer" {
			if t := strings.TrimSpace(m.Content.Text()); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// trailingStart returns the index where the trailing run of user and tool
// messages begins: the input the model has not answered yet.
func trailingStart(msgs []openai.Message) int {
	i := len(msgs)
	for i > 0 && (msgs[i-1].Role == "user" || msgs[i-1].Role == "tool") {
		i--
	}
	return i
}

// callNames maps tool call ids to function names across the conversation.
func callNames(msgs []openai.Message) map[string]string {
	names := map[string]string{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			names[tc.ID] = tc.Function.Name
		}
	}
	return names
}

// transcript renders earlier messages as plain text for a fresh runtime
// session. It keeps the newest messages within budget bytes. A message
// longer than a quarter of the budget loses its middle first, so one large
// message cannot push every older one out. This replays history only; new
// tool calls still go through the native MCP bridge.
func transcript(msgs []openai.Message, budget int) string {
	names := callNames(msgs)
	var lines []string
	for _, m := range msgs {
		if line := renderLine(m, names); line != "" {
			lines = append(lines, line)
		}
	}
	if limit := budget / 4; limit > 0 {
		for i, line := range lines {
			lines[i] = cutMiddle(line, limit, func(n int) string { return fmt.Sprintf("[%d bytes omitted]", n) })
		}
	}
	size := 0
	keep := len(lines)
	for keep > 0 && size+len(lines[keep-1]) <= budget {
		size += len(lines[keep-1]) + 1
		keep--
	}
	out := lines[keep:]
	if keep > 0 {
		out = append([]string{omittedNote(keep)}, out...)
	}
	return strings.Join(out, "\n")
}

// omittedNote is the first line of a transcript that left out keep messages.
func omittedNote(n int) string { return fmt.Sprintf("[%d earlier messages omitted]", n) }

func renderLine(m openai.Message, names map[string]string) string {
	text := strings.TrimSpace(m.Content.Text())
	switch m.Role {
	case "user":
		images := 0
		for _, p := range m.Content.Parts {
			if p.Type == "image_url" {
				images++
			}
		}
		return strings.TrimSpace("[user]: " + text + strings.Repeat(" [image]", images))
	case "assistant":
		var b strings.Builder
		if text != "" {
			b.WriteString("[assistant]: " + text)
		}
		for _, tc := range m.ToolCalls {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "[assistant called tool %s, call id %s, arguments %s]", tc.Function.Name, tc.ID, canonicalJSON(tc.Function.Arguments))
		}
		return b.String()
	case "tool":
		return fmt.Sprintf("[result of tool %s, call id %s]: %s", names[m.ToolCallID], m.ToolCallID, text)
	default:
		return ""
	}
}

// promptBlocks renders new input messages as ACP content blocks.
func promptBlocks(msgs []openai.Message, names map[string]string) []sdk.ContentBlock {
	var blocks []sdk.ContentBlock
	for _, m := range msgs {
		switch m.Role {
		case "user":
			for _, p := range m.Content.Parts {
				switch p.Type {
				case "text":
					if p.Text != "" {
						blocks = append(blocks, sdk.TextBlock(p.Text))
					}
				case "image_url":
					if mime, data, ok := parseDataURL(p.ImageURL.URL); ok {
						blocks = append(blocks, sdk.ImageBlock(data, mime))
					}
				default:
				}
			}
		case "tool":
			blocks = append(blocks, sdk.TextBlock(renderLine(m, names)))
		default:
			if line := renderLine(m, names); line != "" {
				blocks = append(blocks, sdk.TextBlock(line))
			}
		}
	}
	return blocks
}

// spaced ends every text block that another text block follows, images in
// between or not, with a blank line. The runtime joins a prompt's text with
// nothing between the blocks, which would run a tool result into the user's
// next message.
func spaced(blocks []sdk.ContentBlock) []sdk.ContentBlock {
	last := -1 // the latest text block
	for i, b := range blocks {
		if b.Text == nil {
			continue
		}
		if last >= 0 && !strings.HasSuffix(blocks[last].Text.Text, "\n\n") {
			blocks[last] = sdk.TextBlock(blocks[last].Text.Text + "\n\n")
		}
		last = i
	}
	return blocks
}

// OfficialPromptCap is the cap on the text of one prompt, all its text
// blocks together, for the official harness. agy 1.5.18 keeps about 191,500
// bytes of one user message and replaces the rest with "<truncated N
// bytes>", so whatever comes last is what gets lost. Image data does not
// count. The optional harness patch lifts that cut.
const OfficialPromptCap = 188_000

// The text around a replayed transcript.
const (
	replayHead = "The conversation so far, replayed by the gateway because the previous runtime session is gone:\n<conversation>\n"
	replayTail = "\n</conversation>\nContinue the conversation from here. New input follows.\n\n"
)

func textBytes(blocks []sdk.ContentBlock) int {
	n := 0
	for _, b := range blocks {
		if b.Text != nil {
			n += len(b.Text.Text)
		}
	}
	return n
}

// fitText cuts the middle out of the largest text block, again and again,
// until the text of blocks is at most limit bytes. Blocks that are not cut,
// such as the user's trailing question, stay whole. perMessage is the
// runtime's cut that the marker names.
func fitText(blocks []sdk.ContentBlock, limit, perMessage int) []sdk.ContentBlock {
	blocks = slices.Clone(blocks)
	for {
		total, big := 0, -1
		for i, b := range blocks {
			if b.Text == nil {
				continue
			}
			total += len(b.Text.Text)
			if big < 0 || len(b.Text.Text) > len(blocks[big].Text.Text) {
				big = i
			}
		}
		if total <= limit {
			return blocks
		}
		text := blocks[big].Text.Text
		blocks[big] = sdk.TextBlock(cutMiddle(text, len(text)-(total-limit), func(n int) string {
			return fmt.Sprintf("\n[the gateway cut %d bytes here: the runtime reads at most %d bytes per message]\n", n, perMessage)
		}))
	}
}

// cutMiddle shortens s to at most limit bytes by replacing its middle with
// marker(n), where n is the number of bytes removed. The cut falls on rune
// boundaries. The result is always shorter than s; when limit leaves no room
// for the marker, the middle is removed without one.
func cutMiddle(s string, limit int, marker func(n int) string) string {
	if len(s) <= limit {
		return s
	}
	keep := max(0, limit-len(marker(len(s)))) // the marker is longest for the biggest n
	head := keep / 2
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tail := len(s) - (keep - keep/2)
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	if out := s[:head] + marker(tail-head) + s[tail:]; len(out) < len(s) {
		return out
	}
	return s[:head] + s[tail:]
}

// parseDataURL splits a base64 data: URL; validation already checked it.
func parseDataURL(u string) (mime, data string, ok bool) {
	rest, ok := strings.CutPrefix(u, "data:")
	if !ok {
		return "", "", false
	}
	meta, data, ok := strings.Cut(rest, ",")
	if !ok {
		return "", "", false
	}
	mime, ok = strings.CutSuffix(meta, ";base64")
	if !ok {
		return "", "", false
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return "", "", false
	}
	return mime, data, true
}
