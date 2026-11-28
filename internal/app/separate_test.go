package app_test

import (
	"strings"
	"testing"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acptest"
)

func TestUserTextAfterToolResultIsSeparated(t *testing.T) {
	e := newEnv(t, nil)
	const result = "Inspection status: passed"
	const request = "Stop here. Do not make any more changes."
	e.agent.OnPrompt(func(turn *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(turn.Text(), request) {
			return sdk.StopReasonEndTurn, turn.Say("stopped")
		}
		return weatherAgent(turn)
	})
	msgs := []any{user("What is the weather in Paris?")}
	chat := func() map[string]any {
		t.Helper()
		status, reply := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
		if status != 200 {
			t.Fatalf("chat status %d: %v", status, reply)
		}
		return reply
	}
	first := chat()
	calls := toolCalls(t, first)
	if len(calls) != 1 {
		t.Fatalf("expected one tool call: %v", first)
	}
	id := as[string](t, calls[0]["id"])
	msgs = append(msgs, message(t, first), toolResult(id, result+"\n"), user(request))
	chat()
	ids := e.agent.Sessions()
	if len(ids) != 1 {
		t.Fatalf("expected the same session, got %v", ids)
	}
	prompts := e.agent.PromptsOf(ids[0])
	if len(prompts) != 2 {
		t.Fatalf("expected the new user message to start a prompt, got %d prompts", len(prompts))
	}
	got := promptText(prompts[1])
	if strings.Contains(got, result+request) {
		t.Fatalf("the user.s message is glued onto the tool output the user's message onto the tool output: %q", got)
	}
}

func TestUserTextAfterToolImageIsSeparated(t *testing.T) {
	e := newEnv(t, nil)
	const result = "Screenshot captured"
	const request = "Stop here. Do not make any more changes."
	e.agent.OnPrompt(func(turn *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(turn.Text(), request) {
			return sdk.StopReasonEndTurn, turn.Say("stopped")
		}
		return weatherAgent(turn)
	})
	msgs := []any{user("What is the weather in Paris?")}
	first := e.toolChat("mock-1", msgs)
	call := toolCalls(t, first)[0]
	id := as[string](t, call["id"])
	msgs = append(msgs, message(t, first), toolResult(id, result), toolImages(pngURL("screenshot")), user(request))
	e.toolChat("mock-1", msgs)
	sid := e.agent.Sessions()[0]
	prompts := e.agent.PromptsOf(sid)
	images := 0
	for _, b := range prompts[1] {
		if b.Image != nil {
			images++
		}
	}
	if images != 1 {
		t.Fatalf("expected the screenshot on the new turn, got %d images", images)
	}
	got := promptText(prompts[1])
	const marker = "Image content from tool result:"
	if !strings.Contains(got, marker+"\n\n"+request) {
		t.Fatalf("input after the image is not separated from preceding text: %q", got)
	}
}
