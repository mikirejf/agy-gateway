package app_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acptest"
	"github.com/sujoshua/agy-gateway/internal/config"
)

const partialText = "partial answer"

// interruptible streams partialText for a prompt containing "slow" and then
// waits to be canceled, like a long reply; other prompts are echoed.
func interruptible(t *acptest.Turn) (sdk.StopReason, error) {
	text := t.Text()
	switch {
	case strings.Contains(text, "<conversation>"):
		return sdk.StopReasonEndTurn, t.Say("replayed")
	case strings.Contains(text, "slow"):
		if err := t.Say(partialText); err != nil {
			return "", err
		}
		<-t.Ctx.Done()
		return sdk.StopReasonCancelled, nil
	default:
		return sdk.StopReasonEndTurn, t.Say("echo: " + text)
	}
}

// hangUp posts a streaming request, closes the connection like a client whose
// user pressed Esc as soon as text has arrived, and returns that text once the
// gateway has finished the request.
func (e *env) hangUp(body map[string]any) string {
	e.t.Helper()
	body["stream"] = true
	b, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/v1/chat/completions", bytes.NewReader(b))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer closeBody(resp)
	var got string
	sc := bufio.NewScanner(resp.Body)
	for got == "" && sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct{ Content string }
			}
		}
		if json.Unmarshal([]byte(data), &chunk) == nil && len(chunk.Choices) > 0 {
			got = chunk.Choices[0].Delta.Content
		}
	}
	if got == "" {
		e.t.Fatal("the stream ended before any text")
	}
	cancel()
	e.idle()
	return got
}

// slowChat hangs up on a chat whose reply is still streaming.
func (e *env) slowChat(msgs ...any) string {
	e.t.Helper()
	return e.hangUp(map[string]any{"model": "mock-1", "messages": msgs})
}

// sameSession checks that the runtime still has only the session sid and that
// it was never closed.
func (e *env) sameSession(sid string) {
	e.t.Helper()
	if ids := e.agent.Sessions(); !slices.Equal(ids, []string{sid}) || e.created() != 1 || slices.Contains(e.agent.Closed(), sid) {
		e.t.Fatalf("want only session %s, kept open: sessions %v, created %d, closed %v", sid, ids, e.created(), e.agent.Closed())
	}
}

// lastPrompt is the text of the latest prompt the runtime got in sid, and the
// number of prompts it got.
func (e *env) lastPrompt(sid string) (text string, count int) {
	prompts := e.agent.PromptsOf(sid)
	if len(prompts) == 0 {
		return "", 0
	}
	return promptText(prompts[len(prompts)-1]), len(prompts)
}

// TestDisconnectKeepsTheSession: a client that leaves mid-reply does not end
// the conversation. Droid drops the partial reply and sends a marker message
// in its place, or not; either way the next request goes on in the same
// runtime session and sends only its new input.
func TestDisconnectKeepsTheSession(t *testing.T) {
	const marker = "[Request interrupted by user]"
	for _, c := range []struct {
		name   string
		next   func() []any
		prompt string
	}{
		{"partial dropped", func() []any { return []any{user("slow one"), user("next")} }, "next"},
		{"marker, partial dropped", func() []any { return []any{user("slow one"), user(marker), user("next")} }, marker + "\n\nnext"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.agent.OnPrompt(interruptible)
			streamed := e.slowChat(user("slow one"))
			if streamed != partialText {
				t.Fatalf("streamed %q", streamed)
			}
			sid := e.agent.Sessions()[0]
			if e.app.Sessions.Len() != 1 {
				t.Fatalf("the session must stay: live %d", e.app.Sessions.Len())
			}

			msgs := c.next()
			status, r := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
			if status != 200 || message(t, r)["content"] != "echo: "+c.prompt {
				t.Fatalf("%d %v", status, r)
			}
			e.sameSession(sid)
			if p, n := e.lastPrompt(sid); n != 2 || p != c.prompt {
				t.Fatalf("only the new input should be sent: prompt %d is %q", n, p)
			}

			// The history is consistent, whichever shape matched.
			msgs = append(msgs, message(t, r), user("third"))
			status, r = e.chat(map[string]any{"model": "mock-1", "messages": msgs})
			if status != 200 || message(t, r)["content"] != "echo: third" {
				t.Fatalf("%d %v", status, r)
			}
			e.sameSession(sid)
			if p, n := e.lastPrompt(sid); n != 3 || p != "third" {
				t.Fatalf("a normal turn must still match: prompt %d is %q", n, p)
			}
		})
	}
}

// writeWatcher records the first error the response writer returns, to show
// that a test really made a network write fail.
type writeWatcher struct {
	http.ResponseWriter
	failed chan error
}

func (w writeWatcher) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.record(err)
	return n, err
}

func (w writeWatcher) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	w.record(err)
	return err
}

func (w writeWatcher) record(err error) {
	if err == nil {
		return
	}
	select {
	case w.failed <- err:
	default:
	}
}

// TestDisconnectWhileWritingKeepsTheSession: a client that closes its socket
// while the gateway is writing a chunk makes the write fail, not the request
// context end first. That is a disconnect like any other, and the session
// stays.
func TestDisconnectWhileWritingKeepsTheSession(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(turn *acptest.Turn) (sdk.StopReason, error) {
		if turn.Text() != "long answer" {
			if strings.Contains(turn.Text(), "<conversation>") {
				return sdk.StopReasonEndTurn, turn.Say("replayed")
			}
			return sdk.StopReasonEndTurn, turn.Say("same runtime session")
		}
		if err := turn.Say(partialText); err != nil {
			return "", err
		}
		// Many chunks queue up while the client has stopped reading.
		for range 512 {
			if err := turn.Say(strings.Repeat("text ", 250)); err != nil {
				return "", err
			}
		}
		<-turn.Ctx.Done()
		return sdk.StopReasonCancelled, nil
	})
	served := make(chan struct{})
	failed := make(chan error, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		e.app.Handler().ServeHTTP(writeWatcher{ResponseWriter: w, failed: failed}, r)
	}))
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		if tc, ok := c.(*net.TCPConn); ok {
			if err := tc.SetWriteBuffer(1024); err != nil {
				t.Error(err)
			}
		}
		return ctx
	}
	srv.Start()
	defer srv.Close()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("%T is not a TCP connection", conn)
	}
	defer func() { _ = c.Close() }()
	if err := errors.Join(c.SetDeadline(time.Now().Add(5*time.Second)), c.SetReadBuffer(1024), c.SetLinger(0)); err != nil {
		t.Fatal(err)
	}
	payload := `{"model":"mock-1","stream":true,"messages":[{"role":"user","content":"long answer"}]}`
	if _, err := fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		srv.Listener.Addr(), key, len(payload), payload); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeBody(resp)
	sc := bufio.NewScanner(resp.Body)
	for got := false; !got; {
		if !sc.Scan() {
			t.Fatalf("the stream ended before any text: %v", sc.Err())
		}
		got = strings.Contains(sc.Text(), partialText)
	}
	sid := e.agent.Sessions()[0]
	// The client reads no more; the socket backs up before it closes.
	time.Sleep(100 * time.Millisecond)
	_ = c.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not end after the socket closed")
	}
	select {
	case err := <-failed:
		t.Logf("the write failed: %v", err)
	default:
		t.Fatal("no network write failed")
	}

	status, r := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("long answer"), user("next")}})
	if status != 200 || message(t, r)["content"] != "same runtime session" {
		t.Fatalf("%s was not continued: %d %v", sid, status, r)
	}
	e.sameSession(sid)
}

// TestDisconnectedSessionIsParkedAndResumed: the interrupted session idles
// like any other and the next request resumes it.
func TestDisconnectedSessionIsParkedAndResumed(t *testing.T) {
	e := newEnv(t, parkQuickly)
	e.agent.OnPrompt(interruptible)
	e.slowChat(user("slow one"))
	sid := e.agent.Sessions()[0]
	eventually(t, 5*time.Second, "park", func() bool { return e.app.Sessions.Parked() == 1 && slices.Contains(e.agent.Closed(), sid) })

	status, r := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("slow one"), user("next")}})
	if status != 200 || message(t, r)["content"] != "echo: next" {
		t.Fatalf("%d %v", status, r)
	}
	if e.created() != 1 || !slices.Equal(e.agent.Resumed(), []string{sid}) {
		t.Fatalf("created %d, resumed %v", e.created(), e.agent.Resumed())
	}
	if p, n := e.lastPrompt(sid); n != 2 || p != "next" {
		t.Fatalf("prompt %d is %q", n, p)
	}
}

// TestTwoDisconnectsInARow: the client leaves, comes back with a new message,
// leaves again, and the third request still finds the session.
func TestTwoDisconnectsInARow(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(interruptible)
	e.slowChat(user("slow one"))
	sid := e.agent.Sessions()[0]
	e.slowChat(user("slow one"), user("slow two"))
	e.sameSession(sid)

	msgs := []any{user("slow one"), user("slow two"), user("next")}
	status, r := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	if status != 200 || message(t, r)["content"] != "echo: next" {
		t.Fatalf("%d %v", status, r)
	}
	e.sameSession(sid)
	if p, n := e.lastPrompt(sid); n != 3 || p != "next" {
		t.Fatalf("prompt %d is %q", n, p)
	}
}

// TestDisconnectAfterToolResult: Droid's usual interruption comes while the
// model writes text after a tool result. The request that follows still ends
// in that result, which the cut-short turn consumed, and must not be taken as
// a second submission of it.
func TestDisconnectAfterToolResult(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "next") {
			return sdk.StopReasonEndTurn, t.Say("echo: " + t.Text())
		}
		if _, err := t.Call("get_weather", map[string]any{"city": "Paris"}); err != nil {
			return "", err
		}
		if err := t.Say(partialText); err != nil {
			return "", err
		}
		<-t.Ctx.Done()
		return sdk.StopReasonCancelled, nil
	})
	msgs := []any{user("weather")}
	first := e.toolChat("mock-1", msgs)
	called := toolCalls(t, first)
	if len(called) != 1 {
		t.Fatalf("%v", first)
	}
	msgs = append(msgs, message(t, first), toolResult(as[string](t, called[0]["id"]), "rain"))
	sid := e.agent.Sessions()[0]
	e.hangUp(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})

	msgs = append(msgs, user("next"))
	e.toolChat("mock-1", msgs)
	e.sameSession(sid)
	if p, n := e.lastPrompt(sid); n != 2 || p != "next" {
		t.Fatalf("prompt %d is %q", n, p)
	}
}

// TestRestartKeepsTheInterruptedSession: the gateway that restarts after a
// disconnect resumes the session for the next message.
func TestRestartKeepsTheInterruptedSession(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(interruptible)
	e.slowChat(user("slow one"))
	sid := e.agent.Sessions()[0]

	e2 := e.restart(nil)
	before := e2.agent.Created()
	status, r := e2.chat(map[string]any{"model": "mock-1", "messages": []any{user("slow one"), user("next")}})
	if status != 200 || message(t, r)["content"] != "echo: next" {
		t.Fatalf("%d %v", status, r)
	}
	if e2.agent.Created() != before || !slices.Equal(e2.agent.Resumed(), []string{sid}) {
		t.Fatalf("created %d sessions, resumed %v", e2.agent.Created()-before, e2.agent.Resumed())
	}
	if p, n := e2.lastPrompt(sid); n != 2 || p != "next" {
		t.Fatalf("prompt %d is %q", n, p)
	}
}

// TestTimeoutStillClosesTheSession: only a client that left keeps its
// session; a request that ran out of time does not.
func TestTimeoutStillClosesTheSession(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.RequestTimeout = 200 * time.Millisecond })
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if err := t.Say(partialText); err != nil {
			return "", err
		}
		<-t.Ctx.Done()
		return sdk.StopReasonCancelled, nil
	})
	status, r := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("slow one")}})
	if status != http.StatusGatewayTimeout {
		t.Fatalf("%d %v", status, r)
	}
	e.idle()
	if e.app.Sessions.Len() != 0 {
		t.Fatalf("live sessions: %d", e.app.Sessions.Len())
	}
}
