package session

import (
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
	if n := adoptCallIDs(msgs, 1, []string{"only_one"}); n[1].ToolCalls[0].ID != "call_f58cde07358238f9_0" {
		t.Fatal("ids were paired although the call counts differ")
	}
}

func TestUserNote(t *testing.T) {
	image := openai.Message{Role: "user", Content: openai.Content{Set: true, Parts: []openai.Part{{Type: "image_url"}}}}
	for name, c := range map[string]struct {
		in   []openai.Message
		want string
		ok   bool
	}{
		"one":        {[]openai.Message{msg("user", " a ")}, "a", true},
		"two":        {[]openai.Message{msg("user", "a"), msg("user", "b")}, "a\n\nb", true},
		"image":      {[]openai.Message{msg("user", "a"), image}, "", false},
		"assistant":  {[]openai.Message{msg("user", "a"), msg("assistant", "b")}, "", false},
		"empty text": {[]openai.Message{msg("user", " ")}, "", false},
	} {
		if got, ok := userNote(c.in); got != c.want || ok != c.ok {
			t.Errorf("%s: got %q %v, want %q %v", name, got, ok, c.want, c.ok)
		}
	}
}
