package session

import (
	"slices"
	"testing"

	"github.com/sujoshua/agy-gateway/internal/openai"
)

func TestAdoptCallIDs(t *testing.T) {
	msgs := []openai.Message{
		msg("user", "go"),
		{Role: "assistant", ToolCalls: []openai.ToolCall{call("call_f58cde07358238f9_0", "Read", `{}`), call("call_f58cde07358238f9_1", "LS", `{}`)}},
		{Role: "tool", ToolCallID: "call_f58cde07358238f9_1", Content: openai.TextContent("ls")},
		{Role: "tool", ToolCallID: "call_f58cde07358238f9_0", Content: openai.TextContent("read")},
	}
	got := adoptCallIDs(msgs, 1, []string{"call_gw_a", "call_gw_b"})
	if got[1].ToolCalls[0].ID != "call_gw_a" || got[1].ToolCalls[1].ID != "call_gw_b" {
		t.Fatalf("assistant calls: %+v", got[1].ToolCalls)
	}
	if got[2].ToolCallID != "call_gw_b" || got[3].ToolCallID != "call_gw_a" {
		t.Fatalf("results: %q %q", got[2].ToolCallID, got[3].ToolCallID)
	}
	if msgs[1].ToolCalls[0].ID != "call_f58cde07358238f9_0" || msgs[2].ToolCallID != "call_f58cde07358238f9_1" {
		t.Fatal("the request's messages were modified in place")
	}
}

func TestNoticeText(t *testing.T) {
	note := func(text string) openai.Message {
		m := msg("user", text)
		m.Notice = true
		return m
	}
	image := openai.Message{Role: "user", Content: openai.Content{Set: true, Parts: []openai.Part{{Type: "image_url"}}}}
	for name, c := range map[string]struct {
		in   []openai.Message
		want string
		ok   bool
	}{
		"one":           {[]openai.Message{note(" a ")}, "a", true},
		"two":           {[]openai.Message{note("a"), note("b")}, "a\n\nb", true},
		"image":         {[]openai.Message{note("a"), image}, "", false},
		"assistant":     {[]openai.Message{note("a"), msg("assistant", "b")}, "", false},
		"empty text":    {[]openai.Message{note(" ")}, "", false},
		"typed by user": {[]openai.Message{msg("user", "a")}, "", false},
		"notice, typed": {[]openai.Message{note("a"), msg("user", "b")}, "", false},
		"typed, notice": {[]openai.Message{msg("user", "a"), note("b")}, "", false},
	} {
		if got, ok := noticeText(c.in); got != c.want || ok != c.ok {
			t.Errorf("%s: got %q %v, want %q %v", name, got, ok, c.want, c.ok)
		}
	}
}

func TestNoticeDoesNotChangeFingerprint(t *testing.T) {
	typed := msg("user", "Background task completed.")
	notice := typed
	notice.Notice = true
	if fingerprint(typed) != fingerprint(notice) {
		t.Fatal("the notice flag changed the fingerprint")
	}
}

func TestToolImages(t *testing.T) {
	img := func(url string) openai.Part {
		return openai.Part{Type: "image_url", ImageURL: &openai.ImageURL{URL: url}}
	}
	user := func(parts ...openai.Part) openai.Message {
		return openai.Message{Role: "user", Content: openai.Content{Set: true, Parts: parts}}
	}
	marker := openai.Part{Type: "text", Text: toolImageMarker}
	png := "data:image/png;base64,iVBORw0KGgo="
	for name, c := range map[string]struct {
		in     []openai.Message
		images []int // images per message taken
		rest   int
	}{
		"two messages":        {[]openai.Message{user(marker, img(png)), user(marker, img(png), img(png))}, []int{1, 2}, 0},
		"then text":           {[]openai.Message{user(marker, img(png)), msg("user", "note")}, []int{1}, 1},
		"upload":              {[]openai.Message{user(openai.Part{Type: "text", Text: "look"}, img(png))}, nil, 1},
		"named source":        {[]openai.Message{user(openai.Part{Type: "text", Text: "Image content from Read:"}, img(png))}, nil, 1},
		"marker only":         {[]openai.Message{user(marker)}, nil, 1},
		"marker and text":     {[]openai.Message{user(marker, img(png), openai.Part{Type: "text", Text: "x"})}, nil, 1},
		"not base64":          {[]openai.Message{user(marker, img("data:image/png;base64,%%%"))}, nil, 1},
		"upload, then marker": {[]openai.Message{msg("user", "note"), user(marker, img(png))}, nil, 2},
	} {
		images, rest := toolImages(c.in)
		var counts []int
		for _, imgs := range images {
			counts = append(counts, len(imgs))
			for _, i := range imgs {
				if i.MIMEType != "image/png" || string(i.Data) != "\x89PNG\r\n\x1a\n" {
					t.Errorf("%s: image %+v", name, i)
				}
			}
		}
		if !slices.Equal(counts, c.images) || len(rest) != c.rest {
			t.Errorf("%s: images %v, rest %d; want %v, %d", name, counts, len(rest), c.images, c.rest)
		}
	}
}
