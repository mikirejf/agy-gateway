package session

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/openai"
)

func msg(role, text string) openai.Message {
	return openai.Message{Role: role, Content: openai.TextContent(text)}
}

func call(id, name, args string) openai.ToolCall {
	return openai.ToolCall{ID: id, Type: "function", Function: openai.FunctionCall{Name: name, Arguments: args}}
}

func TestFingerprintMatchesEchoes(t *testing.T) {
	a := openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{call("c1", "f", `{"b":1,"a":2}`)}}
	b := openai.Message{Role: "assistant", Content: openai.TextContent("  "), ToolCalls: []openai.ToolCall{call("c1", "f", `{ "a": 2, "b": 1 }`)}}
	if fingerprint(a) != fingerprint(b) {
		t.Fatal("argument formatting or empty content changed the fingerprint")
	}
	if fingerprint(msg("user", "hi")) == fingerprint(msg("assistant", "hi")) {
		t.Fatal("role is not part of the fingerprint")
	}
	// Droid replaces issued call ids with its own when it echoes a response.
	c := a
	c.ToolCalls = []openai.ToolCall{call("call_f58cde07358238f9_0", "f", `{"a":2,"b":1}`)}
	if fingerprint(a) != fingerprint(c) {
		t.Fatal("a renamed call id changed the fingerprint")
	}
}

func TestToolsKeyIgnoresOrder(t *testing.T) {
	x := openai.Tool{Type: "function", Function: openai.FunctionDef{Name: "x", Parameters: []byte(`{"type":"object","properties":{}}`)}}
	y := openai.Tool{Type: "function", Function: openai.FunctionDef{Name: "y"}}
	if toolsKey([]openai.Tool{x, y}) != toolsKey([]openai.Tool{y, x}) {
		t.Fatal("order changed the key")
	}
	if toolsKey(nil) != "" || toolsKey([]openai.Tool{x}) == toolsKey([]openai.Tool{y}) {
		t.Fatal("distinct tool sets share a key")
	}
}

func TestTrailingStartAndSystemText(t *testing.T) {
	msgs := []openai.Message{msg("system", "s"), msg("developer", "d"), msg("user", "u1"), msg("assistant", "a"), msg("tool", "r"), msg("user", "u2")}
	if got := trailingStart(msgs); got != 4 {
		t.Fatalf("trailingStart = %d", got)
	}
	if got := systemText(msgs); got != "s\n\nd" {
		t.Fatalf("systemText = %q", got)
	}
	if trailingStart(nil) != 0 {
		t.Fatal("empty")
	}
}

func TestTranscriptBudget(t *testing.T) {
	msgs := []openai.Message{
		msg("user", strings.Repeat("old ", 50)),
		{Role: "assistant", ToolCalls: []openai.ToolCall{call("c1", "get_weather", `{"city":"Paris"}`)}},
		{Role: "tool", ToolCallID: "c1", Content: openai.TextContent("rain")},
		msg("user", "newest"),
	}
	full := transcript(msgs, 1<<20)
	for _, want := range []string{"[user]: old", "[assistant called tool get_weather, call id c1, arguments {\"city\":\"Paris\"}]", "[result of tool get_weather, call id c1]: rain", "[user]: newest"} {
		if !strings.Contains(full, want) {
			t.Fatalf("transcript lacks %q:\n%s", want, full)
		}
	}

	var many []openai.Message
	for i := range 20 {
		many = append(many, msg("user", fmt.Sprintf("message %02d", i)))
	}
	short := transcript(many, 100)
	if !strings.HasPrefix(short, "[15 earlier messages omitted]\n[user]: message 15\n") || !strings.HasSuffix(short, "[user]: message 19") || len(short) > 100+len("[15 earlier messages omitted]\n") {
		t.Fatalf("budgeted transcript:\n%s", short)
	}
}

// One message larger than the budget must not take every older message
// with it.
func TestTranscriptKeepsSmallOlderMessages(t *testing.T) {
	const budget = 160 * 1024
	msgs := []openai.Message{
		msg("user", "The code word is HERON-3317."),
		msg("assistant", "OK"),
		msg("user", "A build log:\n"+strings.Repeat("the quick brown fox\n", 9000)),
		msg("assistant", "OK"),
	}
	got := transcript(msgs, budget)
	if !strings.Contains(got, "HERON-3317") || strings.Contains(got, "earlier messages omitted") {
		t.Fatalf("a 28-byte first message was dropped although the kept text is only %d bytes of a %d-byte budget: %q", len(got), budget, got[:60])
	}
	if len(got) > budget {
		t.Fatalf("transcript is %d bytes, over the budget", len(got))
	}
}

func TestTranscriptShortensLongMiddleLine(t *testing.T) {
	const budget = 1000
	long := "HEAD-" + strings.Repeat("é", 2000) + "-TAIL"
	msgs := []openai.Message{msg("user", "first"), msg("user", long), msg("assistant", "last")}
	got := transcript(msgs, budget)
	var middle string
	for line := range strings.SplitSeq(got, "\n") {
		if strings.Contains(line, "HEAD-") {
			middle = line
		}
	}
	if middle == "" || len(middle) > budget/4 || !strings.HasPrefix(middle, "[user]: HEAD-") || !strings.HasSuffix(middle, "-TAIL") || !strings.Contains(middle, "bytes omitted]") {
		t.Fatalf("the long line must be shortened, not dropped: %q", got)
	}
	if !strings.Contains(got, "[user]: first") || !utf8.ValidString(got) {
		t.Fatalf("older message lost or a cut split a character: %q", got)
	}
	if got := transcript(msgs, 0); got != "[3 earlier messages omitted]" {
		t.Fatalf("a zero budget keeps nothing: %q", got)
	}
}

func blockTexts(blocks []sdk.ContentBlock) []string {
	var out []string
	for _, b := range blocks {
		if b.Text != nil {
			out = append(out, b.Text.Text)
		}
	}
	return out
}

func TestFitTextCutsTheLargestBlock(t *testing.T) {
	big := "START-" + strings.Repeat("é", 150_000) + "-END"
	blocks := []sdk.ContentBlock{
		sdk.TextBlock(big),
		sdk.ImageBlock(strings.Repeat("A", 400_000), "image/png"),
		sdk.TextBlock(retryNote),
		sdk.TextBlock(jsonInstruction),
		sdk.TextBlock("QUESTION"),
	}
	got := fitText(blocks, OfficialPromptCap-5000, OfficialPromptCap)
	if n := textBytes(got); n > OfficialPromptCap-5000 {
		t.Fatalf("text is %d bytes, over the limit", n)
	}
	if len(got) != len(blocks) || got[1].Image == nil || len(got[1].Image.Data) != 400_000 {
		t.Fatalf("image data must pass through unchanged: %+v", got)
	}
	texts := blockTexts(got)
	if texts[1] != retryNote || texts[2] != jsonInstruction || texts[3] != "QUESTION" {
		t.Fatalf("small blocks must stay whole: %q", texts[1:])
	}
	cut := texts[0]
	if !strings.HasPrefix(cut, "START-") || !strings.HasSuffix(cut, "-END") || !strings.Contains(cut, "[the gateway cut ") || !strings.Contains(cut, "the runtime reads at most 188000 bytes per message]") {
		t.Fatalf("the cut block lost its start, its end or the marker: %q ... %q", cut[:40], cut[len(cut)-40:])
	}
	if !utf8.ValidString(cut) {
		t.Fatal("a cut split a character")
	}
	if untouched := fitText(blocks, textBytes(blocks), OfficialPromptCap); textBytes(untouched) != textBytes(blocks) {
		t.Fatal("text under the limit was cut")
	}
}

func TestFitTextCutsRepeatedlyWhenOneBlockIsNotEnough(t *testing.T) {
	var blocks []sdk.ContentBlock
	for range 6 {
		blocks = append(blocks, sdk.TextBlock(strings.Repeat("x", 100)))
	}
	got := fitText(blocks, 150, OfficialPromptCap)
	if n := textBytes(got); n > 150 {
		t.Fatalf("text is %d bytes, over the limit", n)
	}
}

func TestCutMiddleKeepsRunesWhole(t *testing.T) {
	marker := func(int) string { return "[cut]" }
	s := strings.Repeat("a", 7) + strings.Repeat("ž€😀", 20) + strings.Repeat("b", 7)
	for limit := 0; limit <= len(s); limit++ {
		got := cutMiddle(s, limit, marker)
		if !utf8.ValidString(got) {
			t.Fatalf("limit %d: invalid UTF-8 in %q", limit, got)
		}
		if limit >= len(marker(0))+2 && len(got) > limit {
			t.Fatalf("limit %d: result has %d bytes", limit, len(got))
		}
		if limit < len(s) && len(got) >= len(s) {
			t.Fatalf("limit %d: result is not shorter", limit)
		}
	}
}

func TestPromptBlocks(t *testing.T) {
	img := openai.Message{Role: "user", Content: openai.Content{Set: true, Parts: []openai.Part{
		{Type: "text", Text: "look"},
		{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:image/png;base64,iVBORw0KGgo="}},
	}}}
	tool := openai.Message{Role: "tool", ToolCallID: "c1", Content: openai.TextContent("42")}
	blocks := promptBlocks([]openai.Message{img, tool}, map[string]string{"c1": "calc"})
	if len(blocks) != 3 || blocks[0].Text == nil || blocks[1].Image == nil || blocks[1].Image.MimeType != "image/png" {
		t.Fatalf("blocks: %+v", blocks)
	}
	if blocks[2].Text.Text != "[result of tool calc, call id c1]: 42" {
		t.Fatalf("tool block: %q", blocks[2].Text.Text)
	}
	if _, _, ok := parseDataURL("https://example.com/x.png"); ok {
		t.Fatal("remote URL parsed as data")
	}
}
