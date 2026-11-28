package app_test

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acptest"
	"github.com/sujoshua/agy-gateway/internal/config"
)

// parkQuickly makes the sweep park a session soon after its last request.
func parkQuickly(c *config.Config) {
	c.SessionTTL = 300 * time.Millisecond
}

func assistant(content string) map[string]any {
	return map[string]any{"role": "assistant", "content": content}
}

// TestIdleSessionIsParkedAndResumed: an idle session is closed in the runtime
// but keeps its files and work dir; the next request resumes the same session
// and sends only its new input.
func TestIdleSessionIsParkedAndResumed(t *testing.T) {
	e := newEnv(t, parkQuickly)
	msgs := []any{user("remember PINEAPPLE")}
	status, r1 := e.chat(map[string]any{"model": "mock-1-low", "messages": msgs})
	if status != 200 {
		t.Fatalf("%d %v", status, r1)
	}
	sid := e.agent.Sessions()[0]
	eventually(t, 5*time.Second, "park", func() bool { return e.app.Sessions.Parked() == 1 && slices.Contains(e.agent.Closed(), sid) })
	if e.app.Sessions.Len() != 0 {
		t.Fatalf("live sessions: %d", e.app.Sessions.Len())
	}
	if dirs := e.workDirs(); len(dirs) != 1 || !exists(e.stateFile(sid)) {
		t.Fatalf("a parked session keeps its files: work dirs %v, state file %v", dirs, exists(e.stateFile(sid)))
	}

	msgs = append(msgs, message(t, r1), user("what was the word?"))
	status, r2 := e.chat(map[string]any{"model": "mock-1-low", "messages": msgs})
	if status != 200 || message(t, r2)["content"] != "ok" {
		t.Fatalf("%d %v", status, r2)
	}
	if e.created() != 1 || !slices.Equal(e.agent.Resumed(), []string{sid}) {
		t.Fatalf("created %d sessions, resumed %v", e.created(), e.agent.Resumed())
	}
	prompts := e.agent.PromptsOf(sid)
	if len(prompts) != 2 {
		t.Fatalf("prompts: %d", len(prompts))
	}
	if p := promptText(prompts[1]); p != "what was the word?" {
		t.Fatalf("only the new input should be sent, got %q", p)
	}
	if s := e.agent.Session(sid); s.Model != "mock-1" || s.Level != "low" {
		t.Fatalf("the model must be applied again after a resume: %q %q", s.Model, s.Level)
	}
}

// TestParkedSessionIsResumedOnMissingWorkDir: the system may clear old temp
// dirs while a session is parked.
func TestParkedSessionIsResumedOnMissingWorkDir(t *testing.T) {
	e := newEnv(t, parkQuickly)
	msgs := []any{user("hello")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	sid := e.agent.Sessions()[0]
	eventually(t, 5*time.Second, "park", func() bool { return e.app.Sessions.Parked() == 1 })
	dirs := e.workDirs()
	if err := os.RemoveAll(dirs[0]); err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, message(t, r1), user("again"))
	if status, r2 := e.chat(map[string]any{"model": "mock-1", "messages": msgs}); status != 200 {
		t.Fatalf("%d %v", status, r2)
	}
	if !slices.Equal(e.agent.Resumed(), []string{sid}) || !exists(dirs[0]) {
		t.Fatalf("resumed %v, work dir back: %v", e.agent.Resumed(), exists(dirs[0]))
	}
}

// TestFailedResumeStartsAFreshSession: when the runtime cannot resume a
// parked session, the client still gets its answer, from a new session with
// a replay, and the old session is purged.
func TestFailedResumeStartsAFreshSession(t *testing.T) {
	e := newEnv(t, parkQuickly)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "<conversation>") {
			return sdk.StopReasonEndTurn, t.Say("replayed")
		}
		return sdk.StopReasonEndTurn, t.Say("ok")
	})
	msgs := []any{user("remember PINEAPPLE")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	old := e.agent.Sessions()[0]
	eventually(t, 5*time.Second, "park", func() bool { return e.app.Sessions.Parked() == 1 })
	oldDir := e.workDirs()[0]
	if err := os.RemoveAll(e.stateFile(old)); err != nil {
		t.Fatal(err)
	}

	msgs = append(msgs, message(t, r1), user("what was the word?"))
	status, r2 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	if status != 200 || message(t, r2)["content"] != "replayed" {
		t.Fatalf("the client must not see the failed resume: %d %v", status, r2)
	}
	ids := e.agent.Sessions()
	if len(ids) != 1 || ids[0] == old || e.created() != 2 {
		t.Fatalf("want one new session: %v, created %d", ids, e.created())
	}
	if p := promptText(e.agent.PromptsOf(ids[0])[0]); !strings.Contains(p, "remember PINEAPPLE") || !strings.HasSuffix(p, "what was the word?") {
		t.Fatalf("the new session needs a replay: %q", p)
	}
	eventually(t, 5*time.Second, "old session purged", func() bool { return !exists(oldDir) })
	if e.app.Sessions.Parked() != 0 || e.app.Sessions.Len() != 1 {
		t.Fatalf("parked %d, live %d", e.app.Sessions.Parked(), e.app.Sessions.Len())
	}
}

// TestEvictionParksInsteadOfPurging: a full gateway parks its least recently
// used idle session, which then does not count toward the limit and can be
// resumed.
func TestEvictionParksInsteadOfPurging(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.MaxSessions = 1 })
	chat := func(msgs []any) map[string]any {
		status, r := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
		if status != 200 {
			t.Fatalf("%d %v", status, r)
		}
		return r
	}
	a := []any{user("chat A")}
	a1 := chat(a)
	first := e.agent.Sessions()[0]
	chat([]any{user("chat B")})
	chat([]any{user("chat C")})
	eventually(t, 5*time.Second, "parked", func() bool { return e.app.Sessions.Parked() == 2 && len(e.agent.Closed()) >= 3 }) // discovery, A and B
	if e.app.Sessions.Len() != 1 || e.created() != 3 {
		t.Fatalf("live %d, created %d", e.app.Sessions.Len(), e.created())
	}
	if !exists(e.stateFile(first)) || len(e.workDirs()) != 3 {
		t.Fatalf("evicted sessions keep their files: %v, work dirs %v", exists(e.stateFile(first)), e.workDirs())
	}

	// Chat A comes back: resumed, and room is made by parking C.
	a = append(a, message(t, a1), user("A again"))
	chat(a)
	if !slices.Equal(e.agent.Resumed(), []string{first}) || e.created() != 3 {
		t.Fatalf("resumed %v, created %d", e.agent.Resumed(), e.created())
	}
	eventually(t, 5*time.Second, "C parked", func() bool { return e.app.Sessions.Parked() == 2 })
	if e.app.Sessions.Len() != 1 {
		t.Fatalf("live sessions: %d", e.app.Sessions.Len())
	}
}

// TestFullGatewayAnswers429WhenResuming: resuming a parked session needs room
// like a new one does.
func TestFullGatewayAnswers429WhenResuming(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.MaxSessions = 1 })
	a := []any{user("chat A")}
	_, a1 := e.chat(map[string]any{"model": "mock-1", "messages": a})
	e.chat(map[string]any{"model": "mock-1", "messages": []any{user("chat B")}})
	eventually(t, 5*time.Second, "A parked", func() bool { return e.app.Sessions.Parked() == 1 })

	release := make(chan struct{})
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		<-release
		return sdk.StopReasonEndTurn, t.Say("ok")
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.chat(map[string]any{"model": "mock-1", "messages": []any{user("chat B"), assistant("ok"), user("B again")}})
	}()
	eventually(t, 5*time.Second, "B busy", func() bool { return len(e.agent.PromptsOf(e.agent.Sessions()[len(e.agent.Sessions())-1])) == 2 })
	a = append(a, message(t, a1), user("A again"))
	status, resp := e.chat(map[string]any{"model": "mock-1", "messages": a})
	close(release)
	<-done
	if status != 429 {
		t.Fatalf("want 429: %d %v", status, resp)
	}
	if e.app.Sessions.Parked() != 1 {
		t.Fatalf("the parked session must stay parked: %d", e.app.Sessions.Parked())
	}
}

// TestParkedSessionsAreRetainedThenPurged: the sweep deletes a parked session
// once it has gone unused for the retention time.
func TestParkedSessionsAreRetainedThenPurged(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.SessionTTL = 300 * time.Millisecond
		c.SessionRetention = 1500 * time.Millisecond
	})
	msgs := []any{user("hello")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	sid := e.agent.Sessions()[0]
	eventually(t, 5*time.Second, "park", func() bool { return e.app.Sessions.Parked() == 1 })
	if !exists(e.stateFile(sid)) {
		t.Fatal("a parked session keeps its files")
	}
	eventually(t, 10*time.Second, "purge", func() bool { return e.app.Sessions.Parked() == 0 })
	eventually(t, 5*time.Second, "files removed", func() bool { return !exists(e.stateFile(sid)) && len(e.workDirs()) == 0 })

	msgs = append(msgs, message(t, r1), user("again"))
	if status, r2 := e.chat(map[string]any{"model": "mock-1", "messages": msgs}); status != 200 {
		t.Fatalf("%d %v", status, r2)
	}
	if e.created() != 2 || len(e.agent.Resumed()) != 0 {
		t.Fatalf("created %d, resumed %v", e.created(), e.agent.Resumed())
	}
}

// TestParkedSessionTakesALateToolResult: a call that waited while its session
// was parked still finds the session by its id; the result then starts a new
// turn there.
func TestParkedSessionTakesALateToolResult(t *testing.T) {
	e := newEnv(t, parkQuickly)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "[result of tool") {
			return sdk.StopReasonEndTurn, t.Say("late: " + t.Text())
		}
		r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
		if err != nil {
			r = acptest.ToolResult{IsError: true}
		}
		if r.IsError {
			<-t.Ctx.Done()
			return sdk.StopReasonCancelled, nil
		}
		return sdk.StopReasonEndTurn, t.Say("not reached")
	})
	msgs := []any{user("weather in Paris")}
	body := func() map[string]any {
		return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
	}
	status, r1 := e.chat(body())
	calls := toolCalls(t, r1)
	if status != 200 || len(calls) != 1 {
		t.Fatalf("%d %v", status, r1)
	}
	sid := e.agent.Sessions()[0]
	eventually(t, 5*time.Second, "park", func() bool { return e.app.Sessions.Parked() == 1 })

	msgs = append(msgs, message(t, r1), toolResult(as[string](t, calls[0]["id"]), "rain"))
	status, r2 := e.chat(body())
	if status != 200 || !strings.Contains(as[string](t, message(t, r2)["content"]), "rain") {
		t.Fatalf("%d %v", status, r2)
	}
	if e.created() != 1 || !slices.Equal(e.agent.Resumed(), []string{sid}) {
		t.Fatalf("created %d, resumed %v", e.created(), e.agent.Resumed())
	}
}
