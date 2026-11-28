package app_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acptest"
	"github.com/sujoshua/agy-gateway/internal/config"
)

// indexPath is where the gateway leaves its sessions for the next one.
func (e *env) indexPath() string {
	return filepath.Join(e.home, ".local", "state", "agy-gateway", "sessions.json")
}

// readIndex returns the index file as JSON.
func (e *env) readIndex() map[string]any {
	e.t.Helper()
	data, err := os.ReadFile(e.indexPath())
	if err != nil {
		e.t.Fatal(err)
	}
	var idx map[string]any
	if err := json.Unmarshal(data, &idx); err != nil {
		e.t.Fatalf("%v: %s", err, data)
	}
	return idx
}

// restart stops the gateway and starts another one on what it left behind,
// with the same runtime process model.
func (e *env) restart(mutate func(*config.Config)) *env {
	e.t.Helper()
	e.stop()
	closed := e.agent.Closed()
	n := startEnvIn(e.t, filepath.Dir(e.home), mutate, e.agent)
	n.closedAtStop = closed
	n.waitReady()
	return n
}

func (e *env) toolChat(model string, msgs []any) map[string]any {
	e.t.Helper()
	status, r := e.chat(map[string]any{"model": model, "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 {
		e.t.Fatalf("%d %v", status, r)
	}
	return r
}

// TestRestartResumesSessions: a gateway that stops leaves its sessions in
// the index without closing or purging them; the next gateway takes them
// over and resumes the one a request matches, with a tool server of its own.
func TestRestartResumesSessions(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	msgs := []any{user("What is the weather in Paris?")}
	first := e.toolChat("mock-1-low", msgs)
	id := as[string](t, toolCalls(t, first)[0]["id"])
	msgs = append(msgs, message(t, first), toolResult(id, `{"temp_c":17}`))
	final := e.toolChat("mock-1-low", msgs)
	msgs = append(msgs, message(t, final))
	sid := e.agent.Sessions()[0]
	oldServer := e.agent.ServersOf(sid)[0].Http
	closed, dirs := e.agent.Closed(), e.workDirs()

	e2 := e.restart(nil)
	if exists(e2.indexPath()) {
		t.Fatal("the index must be deleted as soon as it is read")
	}
	if !slices.Equal(e2.closedAtStop, closed) {
		t.Fatalf("shutdown must not send session/close: before %v, after %v", closed, e2.closedAtStop)
	}
	if !exists(e.stateFile(sid)) || !slices.Equal(e2.workDirs(), dirs) {
		t.Fatal("shutdown must not purge")
	}
	if e2.app.Sessions.Parked() != 1 || e2.app.Sessions.Len() != 0 {
		t.Fatalf("parked %d, live %d", e2.app.Sessions.Parked(), e2.app.Sessions.Len())
	}

	e2.agent.OnPrompt(weatherAgent)
	before := e2.agent.Created()
	msgs = append(msgs, user("And what is the weather in Tokyo?"))
	r := e2.toolChat("mock-1-low", msgs)
	calls := toolCalls(t, r)
	if len(calls) != 1 || callArgs(t, calls[0])["city"] != "Tokyo" {
		t.Fatalf("the tool call must reach the client through the new tool server: %v", r)
	}
	if !slices.Equal(e2.agent.Resumed(), []string{sid}) || e2.agent.Created() != before {
		t.Fatalf("resumed %v, created %d sessions", e2.agent.Resumed(), e2.agent.Created()-before)
	}
	servers := e2.agent.ServersOf(sid)
	if len(servers) != 1 || servers[0].Http == nil {
		t.Fatalf("servers: %+v", servers)
	}
	if nu := servers[0].Http; nu.Url == oldServer.Url || nu.Name != oldServer.Name {
		t.Fatalf("want a new tenant URL under the same name: old %+v, new %+v", oldServer, nu)
	}
	prompts := e2.agent.PromptsOf(sid)
	if p := promptText(prompts[len(prompts)-1]); p != "And what is the weather in Tokyo?" {
		t.Fatalf("only the new input should be sent: %q", p)
	}
	msgs = append(msgs, message(t, r), toolResult(as[string](t, calls[0]["id"]), `{"temp_c":21}`))
	if got := message(t, e2.toolChat("mock-1-low", msgs))["content"]; got != `Weather: Tokyo={"temp_c":21}(error=false)` {
		t.Fatalf("final: %v", got)
	}
	if e2.agent.ToolCalls() != 2 {
		t.Fatalf("tool calls through the gateway: %d", e2.agent.ToolCalls())
	}
}

// TestShutdownWritesAnAtomicPrivateIndex checks the file a stopped gateway
// leaves.
func TestShutdownWritesAnAtomicPrivateIndex(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	first := e.toolChat("mock-1", []any{user("What is the weather in Paris?")})
	sid := e.agent.Sessions()[0]
	e.stop()
	info, err := os.Stat(e.indexPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("index: %v %v", info, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(e.indexPath()), "*.tmp")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	idx := e.readIndex()
	list, _ := idx["sessions"].([]any)
	if idx["version"] != 1.0 || len(list) != 1 {
		t.Fatalf("index: %v", idx)
	}
	entry := as[map[string]any](t, list[0])
	for _, k := range []string{"id", "owner", "toolsKey", "workDir", "mcpName", "history", "lastCalls", "lastResults", "lastUsed"} {
		if _, ok := entry[k]; !ok {
			t.Errorf("entry has no %q: %v", k, entry)
		}
	}
	if entry["id"] != sid || entry["mcpName"] != e.agent.ServersOf(sid)[0].Http.Name {
		t.Fatalf("entry: %v", entry)
	}
	if calls := as[[]any](t, entry["lastCalls"]); len(calls) != 1 || calls[0] != toolCalls(t, first)[0]["id"] {
		t.Fatalf("lastCalls: %v", calls)
	}
}

// TestRestartWithAnotherIndexVersionPurges: an index the gateway cannot
// trust is deleted with the sessions it lists, and the chat is replayed.
func TestRestartWithAnotherIndexVersionPurges(t *testing.T) {
	e := newEnv(t, nil)
	msgs := []any{user("remember PINEAPPLE")}
	r1 := e.toolChat("mock-1", msgs)
	msgs = append(msgs, message(t, r1))
	sid := e.agent.Sessions()[0]
	oldDir := e.workDirs()[0]
	e.stop()
	idx := e.readIndex()
	idx["version"] = 99
	data, _ := json.Marshal(idx)
	if err := os.WriteFile(e.indexPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}

	e2 := e.restart(nil)
	if exists(e2.indexPath()) || exists(e2.stateFile(sid)) || exists(oldDir) {
		t.Fatalf("index %v, state file %v, work dir %v", exists(e2.indexPath()), exists(e2.stateFile(sid)), exists(oldDir))
	}
	if e2.app.Sessions.Parked() != 0 {
		t.Fatal("nothing may be restored")
	}
	e2.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "remember PINEAPPLE") {
			return sdk.StopReasonEndTurn, t.Say("replayed")
		}
		return sdk.StopReasonEndTurn, t.Say("lost")
	})
	msgs = append(msgs, user("what was the word?"))
	before := e2.agent.Created()
	if got := message(t, e2.toolChat("mock-1", msgs))["content"]; got != "replayed" {
		t.Fatalf("the chat must be replayed in a new session: %v", got)
	}
	if len(e2.agent.Resumed()) != 0 || e2.agent.Created() != before+1 {
		t.Fatalf("resumed %v, created %d sessions", e2.agent.Resumed(), e2.agent.Created()-before)
	}
}

// TestRestartWithUnreadableIndex: garbage is deleted and ignored.
func TestRestartWithUnreadableIndex(t *testing.T) {
	e := newEnv(t, nil)
	e.stop()
	if err := os.MkdirAll(filepath.Dir(e.indexPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.indexPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	e2 := e.restart(nil)
	if exists(e2.indexPath()) || e2.app.Sessions.Parked() != 0 {
		t.Fatal("the index must be deleted and nothing restored")
	}
}

// TestRestartPurgesOldEntries: sessions unused for the retention time are
// not restored.
func TestRestartPurgesOldEntries(t *testing.T) {
	e := newEnv(t, nil)
	e.toolChat("mock-1", []any{user("hello")})
	sid := e.agent.Sessions()[0]
	dir := e.workDirs()[0]
	e.stop()
	idx := e.readIndex()
	list := as[[]any](t, idx["sessions"])
	as[map[string]any](t, list[0])["lastUsed"] = time.Now().Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano)
	data, _ := json.Marshal(idx)
	if err := os.WriteFile(e.indexPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	e2 := e.restart(nil)
	if e2.app.Sessions.Parked() != 0 || exists(e2.stateFile(sid)) || exists(dir) {
		t.Fatalf("parked %d, state file %v, work dir %v", e2.app.Sessions.Parked(), exists(e2.stateFile(sid)), exists(dir))
	}
}

// TestRestartIgnoresForeignWorkDirs: the index is a file on disk, so a path
// in it that is not a session directory of the gateway is never deleted.
func TestRestartIgnoresForeignWorkDirs(t *testing.T) {
	e := newEnv(t, nil)
	e.stop()
	victim := filepath.Join(t.TempDir(), "s-precious")
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	idx := map[string]any{"version": 99, "sessions": []any{map[string]any{"id": "sess-9", "workDir": victim}}}
	data, _ := json.Marshal(idx)
	if err := os.MkdirAll(filepath.Dir(e.indexPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.indexPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	e.restart(nil)
	if !exists(victim) {
		t.Fatal("a directory outside the work dir was deleted")
	}
}

// TestRestoredNamesAreNotReused: the tool servers of restored sessions keep
// their names, so new ones must be numbered above them.
func TestRestoredNamesAreNotReused(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	var names []string
	chats := map[string][]any{}
	for _, q := range []string{"first chat", "second chat", "third chat"} {
		msgs := []any{user(q)}
		chats[q] = append(msgs, message(t, e.toolChat("mock-1", msgs)))
		sessions := e.agent.Sessions()
		names = append(names, e.agent.ServersOf(sessions[len(sessions)-1])[0].Http.Name)
	}
	if len(names) != 3 || names[0] == names[1] || names[1] == names[2] {
		t.Fatalf("names: %v", names)
	}
	e2 := e.restart(nil)
	if e2.app.Sessions.Parked() != 3 {
		t.Fatalf("parked %d", e2.app.Sessions.Parked())
	}
	e2.toolChat("mock-1", []any{user("a new chat")})
	sessions := e2.agent.Sessions()
	got := e2.agent.ServersOf(sessions[len(sessions)-1])[0].Http.Name
	if slices.Contains(names, got) {
		t.Fatalf("the new tool server %q reuses one of %v", got, names)
	}
	// A restored session keeps its name when it is resumed.
	e2.toolChat("mock-1", append(chats["first chat"], user("more")))
	if got := e2.agent.ServersOf("sess-2")[0].Http.Name; got != names[0] {
		t.Fatalf("resumed session has the tool server %q, want %q", got, names[0])
	}
}

// TestShutdownWithAWaitingToolCall: a turn that waits for a tool result is
// canceled at shutdown, which is quick, and its session is kept.
func TestShutdownWithAWaitingToolCall(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	r := e.toolChat("mock-1", []any{user("What is the weather in Paris?")})
	if finish(t, r) != "tool_calls" {
		t.Fatalf("%v", r)
	}
	sid := e.agent.Sessions()[0]
	start := time.Now()
	e.stop()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	list := as[[]any](t, e.readIndex()["sessions"])
	if len(list) != 1 || as[map[string]any](t, list[0])["id"] != sid {
		t.Fatalf("index: %v", list)
	}
	if !exists(e.stateFile(sid)) {
		t.Fatal("the session's files must stay")
	}
}

// TestShutdownPurgesWhenTheIndexCannotBeWritten: without an index nothing
// could resume the sessions, so their state is deleted.
func TestShutdownPurgesWhenTheIndexCannotBeWritten(t *testing.T) {
	e := newEnv(t, nil)
	e.toolChat("mock-1", []any{user("hello")})
	sid := e.agent.Sessions()[0]
	state := filepath.Join(e.home, ".local")
	if err := os.WriteFile(state, []byte("a file where a directory should be"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.stop()
	if exists(e.stateFile(sid)) || len(e.workDirs()) != 0 {
		t.Fatalf("state file %v, work dirs %v", exists(e.stateFile(sid)), e.workDirs())
	}
}

// TestShutdownPurgesBusySessions: a session that is serving a request has
// not recorded what the runtime already holds, so it is not kept.
func TestShutdownPurgesBusySessions(t *testing.T) {
	e := newEnv(t, nil)
	release := make(chan struct{})
	started := make(chan struct{})
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		close(started)
		select {
		case <-release:
		case <-t.Ctx.Done():
		}
		return sdk.StopReasonCancelled, nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.chat(map[string]any{"model": "mock-1", "messages": []any{user("slow")}})
	}()
	<-started
	sid := e.agent.Sessions()[0]
	start := time.Now()
	e.kill() // the HTTP server waits for the request, which a real shutdown allows for first
	close(release)
	<-done
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	if exists(e.stateFile(sid)) {
		t.Fatal("a busy session's files must be deleted")
	}
}
