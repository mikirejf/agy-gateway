package app_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acptest"
	"github.com/sujoshua/agy-gateway/internal/app"
	"github.com/sujoshua/agy-gateway/internal/config"
)

const key = "test-key"

type env struct {
	t     *testing.T
	agent *acptest.Agent
	app   *app.App
	url   string
	stop  func() // shuts the gateway down and waits until Run returns
	kill  func() // like stop, but leaves the HTTP server to the cleanup

	active atomic.Int64 // chat requests the gateway is still serving
	logs   *syncBuffer  // what the gateway has logged

	closedAtStop []string // session/close calls the runtime had seen when the previous gateway stopped
	home         string   // AGY_GW_RUNTIME_HOME
	work         string   // AGY_GW_WORKDIR
}

// syncBuffer is a log sink that tests read while the gateway writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newEnv(t *testing.T, mutate func(*config.Config)) *env {
	t.Helper()
	e := startEnv(t, mutate, acptest.New())
	e.waitReady()
	return e
}

// startEnv starts a gateway on agent without waiting for it to be ready.
func startEnv(t *testing.T, mutate func(*config.Config), agent *acptest.Agent) *env {
	t.Helper()
	return startEnvIn(t, t.TempDir(), mutate, agent)
}

// startEnvIn starts a gateway whose work dir and runtime home are in dir, so
// a second gateway can start on what the first left there.
func startEnvIn(t *testing.T, dir string, mutate func(*config.Config), agent *acptest.Agent) *env {
	t.Helper()
	cfg, err := config.Load(func(k string) string {
		switch k {
		case "AGY_GW_API_KEYS":
			return key + ",other-key"
		case "AGY_GW_WORKDIR":
			return dir + "/work"
		case "AGY_GW_RUNTIME_HOME":
			return dir + "/home"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(cfg)
	}
	level := slog.LevelInfo
	if testing.Verbose() {
		level = slog.LevelDebug
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, logs), &slog.HandlerOptions{Level: level}))
	agent.SetHome(cfg.RuntimeHome)
	ctx, cancel := context.WithCancel(context.Background())
	a, err := app.New(ctx, cfg, log, "test", agent.Starter())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(ctx) }()
	e := &env{t: t, agent: agent, app: a, logs: logs, home: cfg.RuntimeHome, work: cfg.WorkDir}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.active.Add(1)
		defer e.active.Add(-1)
		a.Handler().ServeHTTP(w, r)
	}))
	kill := sync.OnceFunc(func() {
		cancel()
		<-done
	})
	stop := sync.OnceFunc(func() {
		srv.Close()
		kill()
	})
	t.Cleanup(stop)
	e.url, e.stop, e.kill = srv.URL, stop, kill
	return e
}

// idle waits until the gateway has finished every request it was serving,
// which a client that hung up cannot see.
func (e *env) idle() {
	e.t.Helper()
	eventually(e.t, 5*time.Second, "requests to finish", func() bool { return e.active.Load() == 0 })
}

// stateFile is where the fake runtime keeps a session's conversation.
func (e *env) stateFile(id string) string {
	return filepath.Join(e.home, ".gemini", "antigravity-cli", "conversations", id+".db")
}

// workDirs lists the per-session working directories.
func (e *env) workDirs() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.work)
	if err != nil {
		e.t.Fatal(err)
	}
	var dirs []string
	for _, d := range entries {
		dirs = append(dirs, filepath.Join(e.work, d.Name()))
	}
	return dirs
}

// created counts the sessions the gateway made in the runtime, not the one
// that model discovery makes.
func (e *env) created() int { return e.agent.Created() - 1 }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (e *env) waitReady() {
	e.t.Helper()
	eventually(e.t, 5*time.Second, "runtime ready", func() bool {
		ok, _ := e.app.Runtime.Ready()
		return ok
	})
}

func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *env) do(method, path, apiKey string, body any) *http.Response {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		if s, ok := body.(string); ok {
			r = strings.NewReader(s)
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				e.t.Fatal(err)
			}
			r = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, r)
	if err != nil {
		e.t.Fatal(err)
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

// chat posts a non-streaming request and decodes the JSON reply.
func (e *env) chat(body map[string]any) (status int, reply map[string]any) {
	e.t.Helper()
	return e.chatAs(key, body)
}

func (e *env) chatAs(apiKey string, body map[string]any) (status int, reply map[string]any) {
	e.t.Helper()
	resp := e.do(http.MethodPost, "/v1/chat/completions", apiKey, body)
	defer closeBody(resp)
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		e.t.Fatalf("decoding reply (status %d): %v", resp.StatusCode, err)
	}
	return resp.StatusCode, out
}

type sse struct {
	status int
	chunks []map[string]any
	done   bool
	errors []map[string]any
}

// stream posts a streaming request and collects the SSE events.
func (e *env) stream(body map[string]any) sse {
	e.t.Helper()
	body["stream"] = true
	resp := e.do(http.MethodPost, "/v1/chat/completions", key, body)
	defer closeBody(resp)
	out := sse{status: resp.StatusCode}
	if resp.StatusCode != http.StatusOK {
		var v map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&v)
		out.errors = append(out.errors, v)
		return out
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		e.t.Fatalf("content type %q", ct)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			out.done = true
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			e.t.Fatalf("bad SSE data %q: %v", data, err)
		}
		if _, isErr := v["error"]; isErr {
			out.errors = append(out.errors, v)
			continue
		}
		out.chunks = append(out.chunks, v)
	}
	return out
}

// assemble merges stream chunks into content, tool calls, finish reason and
// usage, the way OpenAI clients do.
func (s sse) assemble(t *testing.T) (content string, calls []map[string]any, finish string, usage map[string]any) {
	t.Helper()
	byIndex := map[int]map[string]any{}
	for _, c := range s.chunks {
		if u, ok := c["usage"].(map[string]any); ok {
			usage = u
		}
		choices, _ := c["choices"].([]any)
		for _, ch := range choices {
			ch := as[map[string]any](t, ch)
			if f, ok := ch["finish_reason"].(string); ok {
				finish = f
			}
			delta, _ := ch["delta"].(map[string]any)
			if txt, ok := delta["content"].(string); ok {
				content += txt
			}
			tcs, _ := delta["tool_calls"].([]any)
			for _, tc := range tcs {
				tc := as[map[string]any](t, tc)
				i := int(as[float64](t, tc["index"]))
				fn := as[map[string]any](t, tc["function"])
				cur, ok := byIndex[i]
				if !ok {
					if tc["id"] == nil || fn["name"] == nil {
						t.Fatalf("first chunk of tool call %d lacks id or name: %v", i, tc)
					}
					cur = map[string]any{"id": tc["id"], "name": fn["name"], "arguments": ""}
					byIndex[i] = cur
				}
				if a, ok := fn["arguments"].(string); ok {
					cur["arguments"] = as[string](t, cur["arguments"]) + a
				}
			}
		}
	}
	for i := range len(byIndex) {
		c, ok := byIndex[i]
		if !ok {
			t.Fatalf("tool call indexes are not dense: %v", byIndex)
		}
		calls = append(calls, c)
	}
	return content, calls, finish, usage
}

var weatherTool = map[string]any{
	"type": "function",
	"function": map[string]any{
		"name":        "get_weather",
		"description": "Get the weather for a city.",
		"parameters": map[string]any{
			"type":       "object",
			"properties": map[string]any{"city": map[string]any{"type": "string"}},
			"required":   []string{"city"},
		},
	},
}

func user(text string) map[string]any { return map[string]any{"role": "user", "content": text} }

func toolResult(id, content string) map[string]any {
	return map[string]any{"role": "tool", "tool_call_id": id, "content": content}
}

func message(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	choices, _ := resp["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("want one choice: %v", resp)
	}
	return as[map[string]any](t, as[map[string]any](t, choices[0])["message"])
}

func finish(t *testing.T, resp map[string]any) string {
	t.Helper()
	choices := as[[]any](t, resp["choices"])
	if len(choices) != 1 {
		t.Fatalf("want one choice: %v", resp)
	}
	return as[string](t, as[map[string]any](t, choices[0])["finish_reason"])
}

func toolCalls(t *testing.T, resp map[string]any) []map[string]any {
	t.Helper()
	raw, _ := message(t, resp)["tool_calls"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		out = append(out, as[map[string]any](t, r))
	}
	return out
}

func callArgs(t *testing.T, call map[string]any) map[string]any {
	t.Helper()
	var args map[string]any
	if err := json.Unmarshal([]byte(as[string](t, as[map[string]any](t, call["function"])["arguments"])), &args); err != nil {
		t.Fatalf("arguments are not JSON: %v", err)
	}
	return args
}

// as asserts the type of a decoded JSON value.
func as[T any](t *testing.T, v any) T {
	t.Helper()
	x, ok := v.(T)
	if !ok {
		t.Fatalf("want %T, got %T: %v", x, v, v)
	}
	return x
}

func closeBody(resp *http.Response) { _ = resp.Body.Close() }

func promptText(blocks []sdk.ContentBlock) string {
	var b strings.Builder
	for _, c := range blocks {
		if c.Text != nil {
			b.WriteString(c.Text.Text)
		}
	}
	return b.String()
}

// weatherAgent calls get_weather for each city named in the prompt and
// answers with the results; other prompts are echoed.
func weatherAgent(t *acptest.Turn) (sdk.StopReason, error) {
	text := t.Text()
	var cities []string
	for _, c := range []string{"Paris", "Tokyo"} {
		if strings.Contains(text, "weather in") && strings.Contains(text, c) {
			cities = append(cities, c)
		}
	}
	if len(cities) == 0 {
		return sdk.StopReasonEndTurn, t.Say("echo: " + text)
	}
	var answers []string
	for _, c := range cities {
		r, err := t.Call("get_weather", map[string]any{"city": c})
		if err != nil {
			return "", err
		}
		answers = append(answers, fmt.Sprintf("%s=%s(error=%v)", c, r.Text, r.IsError))
	}
	return sdk.StopReasonEndTurn, t.Say("Weather: " + strings.Join(answers, "; "))
}

func TestHealthModelsAndAuth(t *testing.T) {
	e := newEnv(t, nil)
	for _, path := range []string{"/healthz", "/readyz"} {
		resp := e.do(http.MethodGet, path, "", nil)
		closeBody(resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
	}
	resp := e.do(http.MethodGet, "/v1/models", "", nil)
	closeBody(resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("models without a key: %d", resp.StatusCode)
	}
	resp = e.do(http.MethodGet, "/v1/models", key, nil)
	defer closeBody(resp)
	var list struct {
		Data []struct{ ID string } `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range list.Data {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []string{"mock-1", "mock-1-low", "mock-1-high"}) {
		t.Fatalf("models: %v", ids)
	}
	resp = e.do(http.MethodPost, "/v1/responses", key, "{}")
	closeBody(resp)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/v1/responses: %d", resp.StatusCode)
	}
}

func TestInvalidRequests(t *testing.T) {
	e := newEnv(t, nil)
	cases := []struct {
		name   string
		body   any
		status int
	}{
		{"bad json", "{", 400},
		{"no model", map[string]any{"messages": []any{user("hi")}}, 400},
		{"no messages", map[string]any{"model": "mock-1"}, 400},
		{"unknown model", map[string]any{"model": "gpt-4o", "messages": []any{user("hi")}}, 404},
		{"n=2", map[string]any{"model": "mock-1", "n": 2, "messages": []any{user("hi")}}, 400},
		{"logprobs", map[string]any{"model": "mock-1", "logprobs": true, "messages": []any{user("hi")}}, 400},
		{"temperature", map[string]any{"model": "mock-1", "temperature": 0.2, "messages": []any{user("hi")}}, 400},
		{"json schema", map[string]any{"model": "mock-1", "response_format": map[string]any{"type": "json_schema"}, "messages": []any{user("hi")}}, 400},
		{"bad role", map[string]any{"model": "mock-1", "messages": []any{map[string]any{"role": "robot", "content": "x"}}}, 400},
		{"stream_options without stream", map[string]any{"model": "mock-1", "stream_options": map[string]any{"include_usage": true}, "messages": []any{user("hi")}}, 400},
		{"orphan tool result", map[string]any{"model": "mock-1", "messages": []any{user("hi"), toolResult("call_x", "1")}}, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := e.do(http.MethodPost, "/v1/chat/completions", key, c.body)
			defer closeBody(resp)
			var v map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&v)
			if resp.StatusCode != c.status || v["error"] == nil {
				t.Fatalf("want %d with an error body, got %d: %v", c.status, resp.StatusCode, v)
			}
		})
	}
	if len(e.agent.Sessions()) != 0 {
		t.Fatalf("invalid requests reached the runtime: %v", e.agent.Sessions())
	}
}

func TestIgnoreUnsupportedSampling(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.IgnoreUnsupported = true })
	status, resp := e.chat(map[string]any{"model": "mock-1", "temperature": 0.2, "max_tokens": 10, "messages": []any{user("hi")}})
	if status != 200 || message(t, resp)["content"] != "ok" {
		t.Fatalf("%d %v", status, resp)
	}
}

// TestToolLoop is the native function-calling round trip: the model's MCP
// call becomes an OpenAI tool call, the client's tool message becomes the
// MCP result, and the same runtime turn finishes the answer.
func TestToolLoop(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	msgs := []any{
		map[string]any{"role": "system", "content": "Be brief."},
		map[string]any{"role": "developer", "content": "Use tools."},
		user("What is the weather in Paris?"),
	}
	status, first := e.chat(map[string]any{"model": "mock-1-low", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 {
		t.Fatalf("%d %v", status, first)
	}
	calls := toolCalls(t, first)
	if finish(t, first) != "tool_calls" || len(calls) != 1 {
		t.Fatalf("want one tool call: %v", first)
	}
	call := calls[0]
	id := as[string](t, call["id"])
	if !strings.HasPrefix(id, "call_") || call["type"] != "function" || as[map[string]any](t, call["function"])["name"] != "get_weather" {
		t.Fatalf("tool call: %v", call)
	}
	if callArgs(t, call)["city"] != "Paris" {
		t.Fatalf("arguments: %v", call)
	}
	// The turn goes on, so only the context is known: its output is not.
	if u := as[map[string]any](t, first["usage"]); u["prompt_tokens"] != float64(100) || u["completion_tokens"] != float64(0) || u["total_tokens"] != float64(100) {
		t.Fatalf("usage on the tool-call response: %v", first["usage"])
	}

	msgs = append(msgs, message(t, first), toolResult(id, `{"temp_c":17}`))
	status, final := e.chat(map[string]any{"model": "mock-1-low", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 {
		t.Fatalf("%d %v", status, final)
	}
	if got := message(t, final)["content"]; got != `Weather: Paris={"temp_c":17}(error=false)` || finish(t, final) != "stop" {
		t.Fatalf("final: %v", final)
	}
	// Two model calls: the context after the second is 110 tokens; the turn's
	// output is 2 words plus 3 thought tokens per call.
	usage := as[map[string]any](t, final["usage"])
	want := map[string]any{"prompt_tokens": 110.0, "completion_tokens": 8.0, "total_tokens": 118.0, "completion_tokens_details": map[string]any{"reasoning_tokens": 6.0}}
	if !reflect.DeepEqual(usage, want) {
		t.Fatalf("usage: %v, want %v", usage, want)
	}
	// The log has the runtime's sums, with the cached reads the response lacks,
	// once for the turn, not for the tool-call response that did not end it.
	logged := e.logs.String()
	const line = `input_tokens=200 cached_read_tokens=10 output_tokens=8 thought_tokens=6 context=110`
	if strings.Count(logged, "turn usage") != 1 || !strings.Contains(logged, line) {
		t.Fatalf("want one line with %s in the log:\n%s", line, logged)
	}

	ids := e.agent.Sessions()
	if len(ids) != 1 {
		t.Fatalf("sessions: %v", ids)
	}
	s := e.agent.Session(ids[0])
	if s.SystemText != "Be brief.\n\nUse tools." && !strings.Contains(s.SystemText, "Be brief.") {
		t.Fatalf("system prompt: %q", s.SystemText)
	}
	if s.Model != "mock-1" || s.Level != "low" {
		t.Fatalf("model %q level %q", s.Model, s.Level)
	}
	if n := len(e.agent.PromptsOf(s.ID)); n != 1 {
		t.Fatalf("the tool result must continue the turn, not start a new prompt: %d prompts", n)
	}

	// Follow-up: same session, and only the new message is sent.
	msgs = append(msgs, message(t, final), user("thanks"))
	status, follow := e.chat(map[string]any{"model": "mock-1-low", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 || message(t, follow)["content"] != "echo: thanks" {
		t.Fatalf("follow-up: %d %v", status, follow)
	}
	prompts := e.agent.PromptsOf(s.ID)
	if len(prompts) != 2 || strings.Contains(promptText(prompts[1]), "Paris") {
		t.Fatalf("history was re-sent: %q", promptText(prompts[len(prompts)-1]))
	}
	if e.app.Sessions.Len() != 1 {
		t.Fatalf("gateway sessions: %d", e.app.Sessions.Len())
	}

	// The same result again is a duplicate.
	status, resp := e.chat(map[string]any{"model": "mock-1-low", "tools": []any{weatherTool}, "messages": msgs[:5]})
	if status != 400 || !strings.Contains(fmt.Sprint(resp["error"]), "already submitted") {
		t.Fatalf("duplicate result: %d %v", status, resp)
	}
}

func TestStreamingToolLoop(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if err := t.Think("pondering"); err != nil {
			return "", err
		}
		long := strings.Repeat("x", 200)
		r, err := t.Call("get_weather", map[string]any{"city": "Paris", "note": long})
		if err != nil {
			return "", err
		}
		for i := range 300 {
			if err := t.Say(fmt.Sprintf("w%d ", i)); err != nil {
				return "", err
			}
		}
		return sdk.StopReasonEndTurn, t.Say(r.Text)
	})
	body := func(msgs []any) map[string]any {
		return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs, "stream_options": map[string]any{"include_usage": true}}
	}
	msgs := []any{user("weather?")}
	s := e.stream(body(msgs))
	if s.status != 200 || !s.done || len(s.errors) > 0 {
		t.Fatalf("stream: %+v", s)
	}
	_, calls, fin, usage := s.assemble(t)
	if fin != "tool_calls" || len(calls) != 1 || usage["prompt_tokens"] != float64(100) || usage["completion_tokens"] != float64(0) || usage["total_tokens"] != float64(100) {
		t.Fatalf("finish %q calls %v usage %v", fin, calls, usage)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(as[string](t, calls[0]["arguments"])), &args); err != nil || args["note"] != strings.Repeat("x", 200) {
		t.Fatalf("streamed arguments: %v %v", calls[0]["arguments"], err)
	}
	fragments := 0
	for _, c := range s.chunks {
		if strings.Contains(fmt.Sprint(c), "arguments") {
			fragments++
		}
	}
	if fragments < 3 {
		t.Fatalf("arguments were not streamed incrementally: %d chunks", fragments)
	}
	reasoning := false
	for _, c := range s.chunks {
		if strings.Contains(fmt.Sprint(c), "reasoning_content:pondering") {
			reasoning = true
		}
	}
	if !reasoning {
		t.Fatal("no reasoning_content chunk")
	}

	msgs = append(msgs,
		map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": calls[0]["id"], "type": "function", "function": map[string]any{"name": "get_weather", "arguments": calls[0]["arguments"]}}}},
		toolResult(as[string](t, calls[0]["id"]), "sunny"))
	s = e.stream(body(msgs))
	content, calls, fin, usage := s.assemble(t)
	if !s.done || fin != "stop" || len(calls) != 0 || !strings.HasSuffix(content, "w299 sunny") || !strings.HasPrefix(content, "w0 w1 ") {
		t.Fatalf("final stream: finish %q, %d calls, content ...%q", fin, len(calls), content[max(0, len(content)-40):])
	}
	if usage == nil || as[float64](t, usage["total_tokens"]) == 0 {
		t.Fatalf("usage: %v", usage)
	}
	last := s.chunks[len(s.chunks)-1]
	if ch, _ := last["choices"].([]any); len(ch) != 0 || last["usage"] == nil {
		t.Fatalf("the usage chunk must come last with empty choices: %v", last)
	}
}

// TestCallsComeOnePerResponse: the runtime runs calls one at a time, and the
// gateway answers as soon as the first one is emitted. A script that asks
// for two at once and a third after them gets three consecutive rounds, with
// parallel_tool_calls set either way.
func TestCallsComeOnePerResponse(t *testing.T) {
	for name, parallel := range map[string]any{"unset": nil, "false": false, "true": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
				var wg sync.WaitGroup
				res := make([]acptest.ToolResult, 2)
				errs := make([]error, 2)
				for i, c := range []string{"Paris", "Tokyo"} {
					wg.Go(func() { res[i], errs[i] = t.Call("get_weather", map[string]any{"city": c}) })
				}
				wg.Wait()
				if err := errors.Join(errs...); err != nil {
					return "", err
				}
				third, err := t.Call("get_weather", map[string]any{"city": "Oslo"})
				if err != nil {
					return "", err
				}
				return sdk.StopReasonEndTurn, t.Say(res[0].Text + "," + res[1].Text + "," + third.Text)
			})
			msgs := []any{user("weather in Paris and Tokyo")}
			seen := map[string]bool{}
			for round := range 4 {
				body := map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
				if parallel != nil {
					body["parallel_tool_calls"] = parallel
				}
				status, r := e.chat(body)
				if status != 200 {
					t.Fatalf("round %d: %d %v", round, status, r)
				}
				if finish(t, r) == "stop" {
					got := as[string](t, message(t, r)["content"])
					if round != 3 || len(seen) != 3 || !strings.Contains(got, "Paris") || !strings.Contains(got, "Tokyo") || !strings.Contains(got, "Oslo") {
						t.Fatalf("round %d final %q after %v", round, got, seen)
					}
					if e.agent.ToolCalls() != 3 || e.app.Sessions.Len() != 1 {
						t.Fatalf("tool calls %d, sessions %d", e.agent.ToolCalls(), e.app.Sessions.Len())
					}
					return
				}
				calls := toolCalls(t, r)
				if len(calls) != 1 || finish(t, r) != "tool_calls" {
					t.Fatalf("round %d: want one call, got %d: %v", round, len(calls), r)
				}
				city := as[string](t, callArgs(t, calls[0])["city"])
				seen[city] = true
				msgs = append(msgs, message(t, r), toolResult(as[string](t, calls[0]["id"]), city))
			}
			t.Fatalf("never finished; saw %v", seen)
		})
	}
}

// TestToolTimeoutThenLateResult lets a call time out in the bridge; the
// late result is then delivered as input of a new turn.
func TestToolTimeoutThenLateResult(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.ToolResultTimeout = 200 * time.Millisecond })
	gaveUp := make(chan string, 1)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "late-result") {
			return sdk.StopReasonEndTurn, t.Say("got the late result")
		}
		r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
		if err != nil {
			return "", err
		}
		gaveUp <- r.Text
		return sdk.StopReasonEndTurn, t.Say("the tool timed out")
	})
	msgs := []any{user("weather")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	calls := toolCalls(t, r1)
	if len(calls) != 1 {
		t.Fatalf("calls: %v", r1)
	}
	select {
	case txt := <-gaveUp:
		if !strings.Contains(txt, "did not return a result") {
			t.Fatalf("timeout result: %q", txt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge did not time the call out")
	}
	sid := e.agent.Sessions()[0]
	eventually(t, 5*time.Second, "turn end", func() bool { return len(e.agent.PromptsOf(sid)) == 1 })

	msgs = append(msgs, message(t, r1), toolResult(as[string](t, calls[0]["id"]), "late-result"))
	status, r2 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 || message(t, r2)["content"] != "got the late result" {
		t.Fatalf("late result: %d %v", status, r2)
	}
	prompts := e.agent.PromptsOf(sid)
	if len(prompts) != 2 || !strings.Contains(promptText(prompts[1]), as[string](t, calls[0]["id"])) {
		t.Fatalf("late result prompt: %q", promptText(prompts[len(prompts)-1]))
	}
}

// TestNewInputInsteadOfResults cancels the waiting turn.
func TestNewInputInsteadOfResults(t *testing.T) {
	e := newEnv(t, nil)
	results := make(chan acptest.ToolResult, 1)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "never mind") {
			return sdk.StopReasonEndTurn, t.Say("ok, dropped")
		}
		r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
		// The cancel may reach the MCP client before the error result does.
		if err != nil {
			r = acptest.ToolResult{Text: err.Error(), IsError: true}
		}
		results <- r
		<-t.Ctx.Done()
		return sdk.StopReasonCancelled, nil
	})
	msgs := []any{user("weather")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	if len(toolCalls(t, r1)) != 1 {
		t.Fatalf("calls: %v", r1)
	}
	msgs = append(msgs, message(t, r1), user("never mind"))
	status, r2 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 || message(t, r2)["content"] != "ok, dropped" {
		t.Fatalf("%d %v", status, r2)
	}
	select {
	case r := <-results:
		if !r.IsError {
			t.Fatalf("the abandoned call must get an error result: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned call never settled")
	}
}

// TestClientDisconnectMidStream closes the connection during a turn; the
// gateway cancels the turn and drops the session.
func TestClientDisconnectMidStream(t *testing.T) {
	e := newEnv(t, nil)
	started := make(chan struct{})
	canceled := make(chan struct{})
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if err := t.Say("partial"); err != nil {
			return "", err
		}
		close(started)
		<-t.Ctx.Done()
		close(canceled)
		return sdk.StopReasonCancelled, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	b, _ := json.Marshal(map[string]any{"model": "mock-1", "stream": true, "messages": []any{user("long")}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	go func() {
		<-started
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		closeBody(resp)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the runtime turn was not canceled")
	}
	e.idle()
	if e.app.Sessions.Len() != 1 || len(e.agent.Closed()) != 1 {
		t.Fatalf("the session must stay: live %d, closed %v", e.app.Sessions.Len(), e.agent.Closed())
	}
}

func TestRequestTimeout(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.RequestTimeout = 200 * time.Millisecond })
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		<-t.Ctx.Done()
		return sdk.StopReasonCancelled, nil
	})
	status, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("slow")}})
	if status != http.StatusGatewayTimeout {
		t.Fatalf("%d %v", status, resp)
	}
	s := e.stream(map[string]any{"model": "mock-1", "messages": []any{user("slow")}})
	if s.status != http.StatusGatewayTimeout {
		t.Fatalf("stream with no output yet must fail with a status: %+v", s)
	}
}

func TestRuntimeErrors(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "quota") {
			return "", sdk.NewInternalError(map[string]any{"error": "RESOURCE_EXHAUSTED: quota"})
		}
		if strings.Contains(t.Text(), "midway") {
			if err := t.Say("half"); err != nil {
				return "", err
			}
		}
		return "", sdk.NewInternalError(map[string]any{"error": "boom"})
	})
	status, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("quota")}})
	if status != http.StatusTooManyRequests {
		t.Fatalf("quota: %d %v", status, resp)
	}
	status, resp = e.chat(map[string]any{"model": "mock-1", "messages": []any{user("x")}})
	if status != http.StatusBadGateway {
		t.Fatalf("error: %d %v", status, resp)
	}
	s := e.stream(map[string]any{"model": "mock-1", "messages": []any{user("midway")}})
	if s.status != 200 || s.done || len(s.errors) != 1 {
		t.Fatalf("an error after output must end the stream with an error event and no [DONE]: %+v", s)
	}
	eventually(t, 5*time.Second, "failed sessions closed", func() bool { return e.app.Sessions.Len() == 0 })
}

// TestUsageWithoutContextUpdates: without a usage_update the prompt tokens
// are the input and cached reads of the turn, the best the runtime gave.
func TestUsageWithoutContextUpdates(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		t.NoContextUpdates()
		return sdk.StopReasonEndTurn, t.Say("one two three")
	})
	_, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("x")}})
	want := map[string]any{"prompt_tokens": 105.0, "completion_tokens": 6.0, "total_tokens": 111.0, "completion_tokens_details": map[string]any{"reasoning_tokens": 3.0}}
	if got := as[map[string]any](t, resp["usage"]); !reflect.DeepEqual(got, want) {
		t.Fatalf("usage: %v, want %v", got, want)
	}
	// The log leaves the context out instead of guessing it.
	if line := `input_tokens=100 cached_read_tokens=5 output_tokens=6 thought_tokens=3` + "\n"; !strings.Contains(e.logs.String(), line) {
		t.Fatalf("want %s in the log:\n%s", line, e.logs.String())
	}

	// A tool-call response has no usage until a usage_update arrives.
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		t.NoContextUpdates()
		_, err := t.Call("get_weather", map[string]any{"city": "Paris"})
		return sdk.StopReasonEndTurn, err
	})
	_, resp = e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": []any{user("y")}})
	if finish(t, resp) != "tool_calls" || resp["usage"] != nil {
		t.Fatalf("usage invented for a tool-call response: %v", resp)
	}
}

func TestUsageNeverInvented(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		t.NoUsage()
		return sdk.StopReasonEndTurn, t.Say("hi")
	})
	_, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("x")}})
	if resp["usage"] != nil {
		t.Fatalf("usage without runtime counts: %v", resp["usage"])
	}
	s := e.stream(map[string]any{"model": "mock-1", "stream_options": map[string]any{"include_usage": true}, "messages": []any{user("x")}})
	if _, _, _, usage := s.assemble(t); usage != nil || !s.done {
		t.Fatalf("stream usage without runtime counts: %v", usage)
	}
	if strings.Contains(e.logs.String(), "turn usage") {
		t.Fatalf("a usage line without runtime counts:\n%s", e.logs.String())
	}
}

func TestStopReasons(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if err := t.Say("cut"); err != nil {
			return "", err
		}
		switch t.Text() {
		case "long":
			return sdk.StopReasonMaxTokens, nil
		case "refuse":
			return sdk.StopReasonRefusal, nil
		}
		return sdk.StopReasonEndTurn, nil
	})
	for in, want := range map[string]string{"long": "length", "refuse": "content_filter", "x": "stop"} {
		_, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user(in)}})
		if finish(t, resp) != want {
			t.Fatalf("%s: finish %q, want %q", in, finish(t, resp), want)
		}
	}
}

// TestJSONObject covers response_format json_object: the instruction is
// added to the prompt, a code fence is removed, an invalid reply is asked
// for once more, and a second invalid reply fails the request.
func TestJSONObject(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		first := promptText(t.Session.Prompts[0])
		switch {
		case !strings.Contains(first, "JSON object"):
			return sdk.StopReasonEndTurn, t.Say("the instruction is missing")
		case strings.Contains(first, "fenced"):
			return sdk.StopReasonEndTurn, t.Say("```json\n{\"a\": 1}\n```")
		case strings.Contains(first, "never"):
			return sdk.StopReasonEndTurn, t.Say("no JSON here")
		case strings.Contains(t.Text(), "not a single valid JSON object"):
			return sdk.StopReasonEndTurn, t.Say(`{"b": 2}`)
		default:
			return sdk.StopReasonEndTurn, t.Say("[1, 2]")
		}
	})
	jsonReq := func(text string) map[string]any {
		return map[string]any{"model": "mock-1", "response_format": map[string]any{"type": "json_object"}, "messages": []any{user(text)}}
	}

	status, resp := e.chat(jsonReq("fenced"))
	if status != 200 || message(t, resp)["content"] != `{"a": 1}` {
		t.Fatalf("fenced: %d %v", status, resp)
	}
	s := e.stream(jsonReq("fenced"))
	if content, _, finish, _ := s.assemble(t); content != `{"a": 1}` || finish != "stop" || !s.done {
		t.Fatalf("fenced stream: %q %q %+v", content, finish, s)
	}

	status, resp = e.chat(jsonReq("array"))
	if status != 200 || message(t, resp)["content"] != `{"b": 2}` {
		t.Fatalf("retry: %d %v", status, resp)
	}
	usage := as[map[string]any](t, resp["usage"])
	if usage["prompt_tokens"] != float64(200) {
		t.Fatalf("usage must cover both turns: %v", usage)
	}

	status, resp = e.chat(jsonReq("never"))
	if status != http.StatusBadGateway {
		t.Fatalf("never: %d %v", status, resp)
	}
	s = e.stream(jsonReq("never"))
	if s.status != http.StatusBadGateway || len(s.chunks) != 0 {
		t.Fatalf("an invalid reply must not reach a streaming client: %+v", s)
	}
}

func TestForeignToolsAreRejected(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		ok, err := t.RequestForeignPermission("run_shell_command")
		if err != nil {
			return "", err
		}
		return sdk.StopReasonEndTurn, t.Say(fmt.Sprint(ok))
	})
	_, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("x")}})
	if message(t, resp)["content"] != "false" {
		t.Fatalf("runtime tool was allowed: %v", resp)
	}
}

// TestOwnersAreIsolated: another key, or another user field, never lands
// in someone else's runtime session.
func TestOwnersAreIsolated(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	msgs := []any{user("weather in Paris")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	calls := toolCalls(t, r1)
	if len(calls) != 1 {
		t.Fatalf("%v", r1)
	}
	msgs = append(msgs, message(t, r1), toolResult(as[string](t, calls[0]["id"]), "spoofed"))
	status, r2 := e.chatAs("other-key", map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 {
		t.Fatalf("%d %v", status, r2)
	}
	if strings.Contains(fmt.Sprint(r2), "Weather: Paris=spoofed") {
		t.Fatal("another key resolved the call")
	}
	if e.app.Sessions.Len() != 2 {
		t.Fatalf("want a separate session, have %d", e.app.Sessions.Len())
	}
	status, r3 := e.chat(map[string]any{"model": "mock-1", "user": "alice", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 || strings.Contains(fmt.Sprint(r3), "Weather: Paris=spoofed") || e.app.Sessions.Len() != 3 {
		t.Fatalf("user field must isolate: %d %v (sessions %d)", status, r3, e.app.Sessions.Len())
	}
}

func TestConcurrentResultsAreBusy(t *testing.T) {
	e := newEnv(t, nil)
	release := make(chan struct{})
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if _, err := t.Call("get_weather", map[string]any{"city": "Paris"}); err != nil {
			return "", err
		}
		<-release
		return sdk.StopReasonEndTurn, t.Say("done")
	})
	msgs := []any{user("w")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	calls := toolCalls(t, r1)
	msgs = append(msgs, message(t, r1), toolResult(as[string](t, calls[0]["id"]), "1"))
	body := map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
	first := make(chan int, 1)
	go func() {
		s, _ := e.chat(body)
		first <- s
	}()
	eventually(t, 5*time.Second, "result delivered", func() bool { return e.agent.ToolCalls() == 1 && len(first) == 0 })
	time.Sleep(50 * time.Millisecond)
	status, resp := e.chat(body)
	if status != http.StatusConflict {
		t.Fatalf("want 409 while the first request is in flight: %d %v", status, resp)
	}
	close(release)
	if s := <-first; s != 200 {
		t.Fatalf("first: %d", s)
	}
}

func TestEvictionWhenFull(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.MaxSessions = 1 })
	_, _ = e.chat(map[string]any{"model": "mock-1", "messages": []any{user("one")}})
	first := e.agent.Sessions()
	_, _ = e.chat(map[string]any{"model": "mock-1", "messages": []any{user("two")}})
	eventually(t, 5*time.Second, "eviction", func() bool { return slices.Contains(e.agent.Closed(), first[0]) })
	if e.app.Sessions.Len() != 1 {
		t.Fatalf("sessions: %d", e.app.Sessions.Len())
	}

	// A full gateway with only busy sessions answers 429.
	release := make(chan struct{})
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		<-release
		return sdk.StopReasonEndTurn, t.Say("ok")
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.chat(map[string]any{"model": "mock-1", "messages": []any{user("three")}})
	}()
	eventually(t, 5*time.Second, "busy session", func() bool { return len(e.agent.Sessions()) == 1 && e.agent.Sessions()[0] != first[0] })
	time.Sleep(50 * time.Millisecond)
	status, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("four")}})
	close(release)
	<-done
	if status != http.StatusTooManyRequests {
		t.Fatalf("want 429: %d %v", status, resp)
	}
}

// TestCrashResumesIdleSessions restarts the runtime between turns.
func TestCrashResumesIdleSessions(t *testing.T) {
	e := newEnv(t, nil)
	msgs := []any{user("hello")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	sid := e.agent.Sessions()[0]
	e.agent.Crash()
	eventually(t, 10*time.Second, "restart", func() bool { return e.agent.Starts() == 2 })
	e.waitReady()
	msgs = append(msgs, message(t, r1), user("again"))
	status, r2 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	if status != 200 || message(t, r2)["content"] != "ok" {
		t.Fatalf("%d %v", status, r2)
	}
	if !slices.Contains(e.agent.Resumed(), sid) || len(e.agent.PromptsOf(sid)) != 2 {
		t.Fatalf("session was not resumed: resumed %v", e.agent.Resumed())
	}
}

// TestCrashMidTurnReplays loses a session while a tool call is pending;
// the client's result then starts a new session with a replayed transcript.
func TestCrashMidTurnReplays(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "<conversation>") {
			return sdk.StopReasonEndTurn, t.Say("recovered")
		}
		_, err := t.Call("get_weather", map[string]any{"city": "Paris"})
		return sdk.StopReasonEndTurn, err
	})
	msgs := []any{user("weather in Paris")}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	calls := toolCalls(t, r1)
	if len(calls) != 1 {
		t.Fatalf("%v", r1)
	}
	e.agent.Crash()
	eventually(t, 10*time.Second, "restart", func() bool { return e.agent.Starts() == 2 })
	e.waitReady()
	eventually(t, 5*time.Second, "lost session closed", func() bool { return e.app.Sessions.Len() == 0 })
	msgs = append(msgs, message(t, r1), toolResult(as[string](t, calls[0]["id"]), "rain"))
	status, r2 := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
	if status != 200 || message(t, r2)["content"] != "recovered" {
		t.Fatalf("%d %v", status, r2)
	}
	ids := e.agent.Sessions()
	p := e.agent.PromptsOf(ids[len(ids)-1])
	txt := promptText(p[0])
	if !strings.Contains(txt, "weather in Paris") || !strings.Contains(txt, "rain") {
		t.Fatalf("replay prompt: %q", txt)
	}
}

func TestNotReadyIs503(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.Crash()
	eventually(t, 5*time.Second, "down", func() bool { ok, _ := e.app.Runtime.Ready(); return !ok })
	status, resp := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("x")}})
	if status != http.StatusServiceUnavailable {
		t.Fatalf("%d %v", status, resp)
	}
}

const usageReport = "### Session Usage\n- **Session total:** data not available yet\n\n### Quota Limits\n- **Gemini Models**\n  - **Weekly Limit Remaining:** 40% remaining (resets Oct 02, 2026, 08:22 UTC)\n"

// TestQuotaExhausted covers the runtime's quota message: it becomes a 429
// that says when to retry, later requests fail fast until then, and a
// quota report with limits left lifts the block.
func TestQuotaExhausted(t *testing.T) {
	e := newEnv(t, nil)
	var prompts atomic.Int32
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if t.Text() == "/usage" {
			return sdk.StopReasonEndTurn, t.Say(usageReport)
		}
		prompts.Add(1)
		return sdk.StopReasonEndTurn, t.Say("Usage Limit Reached\n\nYou have reached your current quota for this period. Your limit will reset in 2 hours, 30 minutes.")
	})

	body := map[string]any{"model": "mock-1", "stream": true, "messages": []any{user("x")}}
	resp := e.do(http.MethodPost, "/v1/chat/completions", key, body)
	var reply struct {
		Error struct {
			Type            string `json:"type"`
			ResetsAt        int64  `json:"resets_at"`
			ResetsInSeconds int64  `json:"resets_in_seconds"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	closeBody(resp)
	ra, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	if resp.StatusCode != http.StatusTooManyRequests || reply.Error.Type != "usage_limit_reached" ||
		ra < 9000-5 || ra > 9000 || reply.Error.ResetsInSeconds != int64(ra) || reply.Error.ResetsAt < time.Now().Unix()+8990 {
		t.Fatalf("quota: %d Retry-After %q %+v", resp.StatusCode, resp.Header.Get("Retry-After"), reply)
	}

	status, out := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("y")}})
	if status != http.StatusTooManyRequests || prompts.Load() != 1 {
		t.Fatalf("a request before the reset must fail without reaching the runtime: %d %v (prompts %d)", status, out, prompts.Load())
	}

	resp = e.do(http.MethodGet, "/v1/quota", key, nil)
	var q struct {
		Limited bool `json:"limited"`
		Groups  []struct {
			Name    string `json:"name"`
			Buckets []struct {
				Name             string `json:"name"`
				RemainingPercent int    `json:"remaining_percent"`
				ResetsAt         int64  `json:"resets_at"`
			} `json:"buckets"`
		} `json:"groups"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&q); err != nil {
		t.Fatal(err)
	}
	closeBody(resp)
	if resp.StatusCode != http.StatusOK || q.Limited || len(q.Groups) != 1 || q.Groups[0].Name != "Gemini Models" ||
		len(q.Groups[0].Buckets) != 1 || q.Groups[0].Buckets[0].RemainingPercent != 40 ||
		q.Groups[0].Buckets[0].ResetsAt != time.Date(2026, 10, 2, 8, 22, 0, 0, time.UTC).Unix() {
		t.Fatalf("quota report: %d %+v", resp.StatusCode, q)
	}
	e.chat(map[string]any{"model": "mock-1", "messages": []any{user("z")}})
	if prompts.Load() != 2 {
		t.Fatalf("a report with limits left must lift the block (prompts %d)", prompts.Load())
	}
	eventually(t, 5*time.Second, "sessions closed", func() bool { return e.app.Sessions.Len() == 0 })
}

// TestClientRenamedCallIDs: Droid replaces the tool call ids the gateway
// issued with its own ("call_<16 hex>_<n>") in the echoed assistant message
// and in the results. The results must still continue the same runtime turn.
func TestClientRenamedCallIDs(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	msgs := []any{
		map[string]any{"role": "system", "content": "You are Droid."},
		user("<system-reminder>tool catalog</system-reminder>"),
		user("What is the weather in Paris?"),
	}
	body := func() map[string]any {
		return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
	}
	status, first := e.chat(body())
	if status != 200 || finish(t, first) != "tool_calls" {
		t.Fatalf("%d %v", status, first)
	}
	call := toolCalls(t, first)[0]
	const droidID = "call_f58cde07358238f9_0"
	echoed := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
		"id": droidID, "type": "function",
		"function": map[string]any{"name": "get_weather", "arguments": as[map[string]any](t, call["function"])["arguments"]},
	}}}
	msgs = append(msgs, echoed, toolResult(droidID, `{"temp_c":17}`))
	status, final := e.chat(body())
	if status != 200 || message(t, final)["content"] != `Weather: Paris={"temp_c":17}(error=false)` {
		t.Fatalf("final: %d %v", status, final)
	}
	ids := e.agent.Sessions()
	if len(ids) != 1 || len(e.agent.PromptsOf(ids[0])) != 1 {
		t.Fatalf("the result must continue the same turn: sessions %v", ids)
	}

	msgs = append(msgs, message(t, final), user("thanks"))
	status, follow := e.chat(body())
	if status != 200 || message(t, follow)["content"] != "echo: thanks" {
		t.Fatalf("follow-up: %d %v", status, follow)
	}
	if len(e.agent.Sessions()) != 1 || len(e.agent.PromptsOf(ids[0])) != 2 {
		t.Fatalf("follow-up did not reuse the session: %v", e.agent.Sessions())
	}
}

const droidNotice = "Background task completed.\ntask_id: a793fa84\ntype: grunt\nreason: completed"

func notice(text string) map[string]any { return map[string]any{"role": "system", "content": text} }

// TestMidChatSystemNoticeWithToolResult is the shape Droid sends when a
// background task ends while a tool call is waiting: the tool result and a
// trailing system message arrive in one request. The result must settle the
// waiting call, and the notice must still reach the model.
func TestMidChatSystemNoticeWithToolResult(t *testing.T) {
	t.Run("background task", func(t *testing.T) {
		testNoticeWithToolResult(t, notice(droidNotice), "Background task completed")
	})
	t.Run("system reminder", func(t *testing.T) {
		// Droid sends its reminders as user messages.
		testNoticeWithToolResult(t, user("<system-reminder>TodoWrite has not been called.</system-reminder>"), "TodoWrite has not been called")
	})
}

func testNoticeWithToolResult(t *testing.T, note map[string]any, noteText string) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if !strings.Contains(t.Text(), "weather in") {
			return sdk.StopReasonEndTurn, t.Say("echo: " + t.Text())
		}
		r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
		if err != nil {
			return "", err
		}
		return sdk.StopReasonEndTurn, t.Say(fmt.Sprintf("result=%s error=%v", r.Text, r.IsError))
	})
	msgs := []any{
		map[string]any{"role": "system", "content": "You are Droid."},
		user("What is the weather in Paris?"),
	}
	body := func() map[string]any {
		return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
	}
	status, first := e.chat(body())
	if status != 200 || finish(t, first) != "tool_calls" {
		t.Fatalf("%d %v", status, first)
	}
	id := as[string](t, toolCalls(t, first)[0]["id"])

	msgs = append(msgs, message(t, first), toolResult(id, `{"temp_c":17}`), note)
	status, final := e.chat(body())
	if status != 200 {
		t.Fatalf("a request ending in a notice must be served: %d %v", status, final)
	}
	got := as[string](t, message(t, final)["content"])
	if !strings.Contains(got, `result={"temp_c":17}`) || !strings.Contains(got, "error=false") {
		t.Fatalf("the tool result must settle the waiting call: %q", got)
	}
	if !strings.Contains(got, noteText) {
		t.Fatalf("the notice never reached the model: %q", got)
	}
	ids := e.agent.Sessions()
	if len(ids) != 1 {
		t.Fatalf("sessions: %v", ids)
	}
	if n := len(e.agent.PromptsOf(ids[0])); n != 1 {
		t.Fatalf("the turn must continue, not restart: %d prompts", n)
	}

	// Droid repeats the converted message in every later request; the
	// conversation must still be found by its recorded prefix.
	msgs = append(msgs, message(t, final), user("thanks"))
	status, follow := e.chat(body())
	if status != 200 || message(t, follow)["content"] != "echo: thanks" {
		t.Fatalf("follow-up: %d %v", status, follow)
	}
	if len(e.agent.Sessions()) != 1 || e.app.Sessions.Len() != 1 || len(e.agent.PromptsOf(ids[0])) != 2 {
		t.Fatalf("follow-up did not reuse the session: %v", e.agent.Sessions())
	}
	if p := promptText(e.agent.PromptsOf(ids[0])[1]); strings.Contains(p, noteText) || strings.Contains(p, "Paris") {
		t.Fatalf("history was re-sent: %q", p)
	}
}

// TestUserTextAfterToolResultIsItsOwnPrompt: a message the user typed while
// tools ran must reach the model as a prompt, not as part of a tool result,
// and the model must still get the results.
func TestUserTextAfterToolResultIsItsOwnPrompt(t *testing.T) {
	for name, after := range map[string][]any{
		"user text":                {user("Change of plan: reply exactly PINEAPPLE.")},
		"notice, then user text":   {notice(droidNotice), user("Change of plan: reply exactly PINEAPPLE.")},
		"user text, then a notice": {user("Change of plan: reply exactly PINEAPPLE."), notice(droidNotice)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			results := make(chan acptest.ToolResult, 1)
			e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
				if strings.Contains(t.Text(), "PINEAPPLE") {
					return sdk.StopReasonEndTurn, t.Say("echo: " + t.Text())
				}
				r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
				if err != nil {
					r = acptest.ToolResult{Text: err.Error(), IsError: true}
				}
				results <- r
				<-t.Ctx.Done()
				return sdk.StopReasonCancelled, nil
			})
			body := func(msgs []any) map[string]any {
				return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
			}
			msgs := []any{user("What is the weather in Paris?")}
			status, first := e.chat(body(msgs))
			if status != 200 || len(toolCalls(t, first)) != 1 {
				t.Fatalf("%d %v", status, first)
			}
			id := as[string](t, toolCalls(t, first)[0]["id"])
			msgs = append(msgs, message(t, first), toolResult(id, `{"temp_c":17}`))
			msgs = append(msgs, after...)
			status, final := e.chat(body(msgs))
			if status != 200 {
				t.Fatalf("%d %v", status, final)
			}
			if r := <-results; !r.IsError {
				t.Fatalf("the waiting call must be stopped: %+v", r)
			}
			prompts := e.agent.PromptsOf(e.agent.Sessions()[0])
			if len(prompts) != 2 {
				t.Fatalf("the user's message must start a new prompt; prompts: %d", len(prompts))
			}
			last := promptText(prompts[1])
			for _, want := range []string{`{"temp_c":17}`, "PINEAPPLE"} {
				if !strings.Contains(last, want) {
					t.Fatalf("the new prompt lacks %q: %q", want, last)
				}
			}
			if strings.Contains(last, "[message from the client]") {
				t.Fatalf("the user's text was folded into the result: %q", last)
			}
			if logged := e.logs.String(); strings.Count(logged, "turn usage") != 2 || !strings.Contains(logged, "stop="+string(sdk.StopReasonCancelled)) {
				t.Fatalf("the canceled turn's usage must be logged too:\n%s", logged)
			}
			if got := as[string](t, message(t, final)["content"]); !strings.HasPrefix(got, "echo: ") {
				t.Fatalf("final: %q", got)
			}
		})
	}
}

// TestMidChatSystemNoticeStartsTurn: a notice after a finished turn is new
// input of its own.
func TestMidChatSystemNoticeStartsTurn(t *testing.T) {
	e := newEnv(t, nil)
	msgs := []any{
		map[string]any{"role": "system", "content": "You are Droid."},
		user("hello"),
	}
	_, r1 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	msgs = append(msgs, message(t, r1), notice(droidNotice))
	status, r2 := e.chat(map[string]any{"model": "mock-1", "messages": msgs})
	if status != 200 {
		t.Fatalf("%d %v", status, r2)
	}
	ids := e.agent.Sessions()
	if len(ids) != 1 || len(e.agent.PromptsOf(ids[0])) != 2 || !strings.Contains(promptText(e.agent.PromptsOf(ids[0])[1]), "Background task completed") {
		t.Fatalf("the notice must be a prompt of the same session: %v", ids)
	}
}

// TestRetryAfterEmptyReply is what Droid does with a reply that has no text
// and no tool calls: it drops the reply and sends the same request again. The
// session must go on with a note, not start over with a replayed transcript.
func TestRetryAfterEmptyReply(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		switch text := t.Text(); {
		case strings.Contains(text, "did not accept your last reply"):
			return sdk.StopReasonEndTurn, t.Say("waiting for the task")
		case strings.Contains(text, "<conversation>"):
			return sdk.StopReasonEndTurn, t.Say("replayed")
		case strings.Contains(text, "hello"):
			return sdk.StopReasonEndTurn, t.Say("\n")
		default:
			return sdk.StopReasonEndTurn, t.Say("echo: " + text)
		}
	})
	msgs := []any{
		map[string]any{"role": "system", "content": "You are Droid."},
		user("hello"),
	}
	body := func() map[string]any { return map[string]any{"model": "mock-1", "messages": msgs} }
	status, empty := e.chat(body())
	if status != 200 || message(t, empty)["content"] != "\n" {
		t.Fatalf("%d %v", status, empty)
	}
	status, retried := e.chat(body())
	if status != 200 || message(t, retried)["content"] != "waiting for the task" {
		t.Fatalf("retry: %d %v", status, retried)
	}
	ids := e.agent.Sessions()
	if len(ids) != 1 || e.app.Sessions.Len() != 1 || len(e.agent.PromptsOf(ids[0])) != 2 {
		t.Fatalf("the retry must continue the session: %v", ids)
	}
	if p := promptText(e.agent.PromptsOf(ids[0])[1]); strings.Contains(p, "hello") {
		t.Fatalf("history was re-sent: %q", p)
	}

	msgs = append(msgs, message(t, retried), user("thanks"))
	status, follow := e.chat(body())
	if status != 200 || message(t, follow)["content"] != "echo: thanks" {
		t.Fatalf("follow-up: %d %v", status, follow)
	}
	if len(e.agent.Sessions()) != 1 || len(e.agent.PromptsOf(ids[0])) != 3 {
		t.Fatalf("follow-up did not reuse the session: %v", e.agent.Sessions())
	}
}

// TestRetryAfterEmptyReplyToToolResult: the empty reply ends the turn a tool
// result continued, so the retried request ends with that result again. It is
// neither a late result nor a result submitted twice.
func TestRetryAfterEmptyReplyToToolResult(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("renamed=%v", renamed), func(t *testing.T) {
			e := newEnv(t, nil)
			e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
				if strings.Contains(t.Text(), "did not accept your last reply") {
					return sdk.StopReasonEndTurn, t.Say("Paris is rainy")
				}
				if _, err := t.Call("get_weather", map[string]any{"city": "Paris"}); err != nil {
					return "", err
				}
				return sdk.StopReasonEndTurn, t.Say("\n")
			})
			msgs := []any{user("weather in Paris")}
			body := func() map[string]any {
				return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
			}
			_, first := e.chat(body())
			call := toolCalls(t, first)[0]
			id := as[string](t, call["id"])
			echoed := message(t, first)
			if renamed {
				id = "call_f58cde07358238f9_0"
				echoed = map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
					"id": id, "type": "function",
					"function": map[string]any{"name": "get_weather", "arguments": as[map[string]any](t, call["function"])["arguments"]},
				}}}
			}
			msgs = append(msgs, echoed, toolResult(id, "rain"))
			status, empty := e.chat(body())
			if status != 200 || message(t, empty)["content"] != "\n" {
				t.Fatalf("%d %v", status, empty)
			}
			status, retried := e.chat(body())
			if status != 200 || message(t, retried)["content"] != "Paris is rainy" {
				t.Fatalf("retry: %d %v", status, retried)
			}
			ids := e.agent.Sessions()
			if len(ids) != 1 || len(e.agent.PromptsOf(ids[0])) != 2 {
				t.Fatalf("the retry must continue the session: %v", ids)
			}
		})
	}
}

// TestRetryAfterEmptyReplyOfIdenticalChat: two identical chats wait on the
// same tool call. One answers it, gets an empty reply, and is retried; the
// other's first result must still settle its own call, not take that retry.
// Only issued ids can tell such chats apart: results with renamed ids that
// match both start a new session (TestRenamedCallIDsOfIdenticalChats).
func TestRetryAfterEmptyReplyOfIdenticalChat(t *testing.T) {
	e := newEnv(t, nil)
	var mu sync.Mutex
	settled := map[string]string{}
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "did not accept your last reply") {
			return sdk.StopReasonEndTurn, t.Say("retried")
		}
		r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
		if err != nil {
			return "", err
		}
		mu.Lock()
		settled[t.Session.ID] = r.Text
		mu.Unlock()
		return sdk.StopReasonEndTurn, t.Say("\n")
	})
	start := []any{user("weather in Paris")}
	body := func(msgs []any) map[string]any {
		return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
	}
	withResult := func(first map[string]any) []any {
		id := as[string](t, toolCalls(t, first)[0]["id"])
		return append(slices.Clone(start), message(t, first), toolResult(id, "rain"))
	}
	_, firstA := e.chat(body(start))
	_, firstB := e.chat(body(start))
	ids := e.agent.Sessions()
	if len(ids) != 2 {
		t.Fatalf("want two sessions: %v", ids)
	}
	a, b := withResult(firstA), withResult(firstB)

	if status, r := e.chat(body(a)); status != 200 || message(t, r)["content"] != "\n" {
		t.Fatalf("A: %d %v", status, r)
	}
	if status, r := e.chat(body(b)); status != 200 || message(t, r)["content"] != "\n" {
		t.Fatalf("B's first result must reach its own turn: %d %v", status, r)
	}
	mu.Lock()
	if settled[ids[0]] != "rain" || settled[ids[1]] != "rain" {
		t.Fatalf("both calls must settle: %v", settled)
	}
	mu.Unlock()
	if status, r := e.chat(body(a)); status != 200 || message(t, r)["content"] != "retried" {
		t.Fatalf("A's retry: %d %v", status, r)
	}
	if len(e.agent.Sessions()) != 2 || len(e.agent.PromptsOf(ids[0])) != 2 || len(e.agent.PromptsOf(ids[1])) != 1 {
		t.Fatalf("the retry must continue A only: A %d prompts, B %d", len(e.agent.PromptsOf(ids[0])), len(e.agent.PromptsOf(ids[1])))
	}
}

// TestCancellationOnlyAffectsItsOwnWaitingChat: two identical chats wait on a
// tool call; a "never mind" in one must not cancel the call waiting in the other.
func TestCancellationOnlyAffectsItsOwnWaitingChat(t *testing.T) {
	e := newEnv(t, nil)
	canceled := make(chan string, 2)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		if strings.Contains(t.Text(), "never mind") {
			return sdk.StopReasonEndTurn, t.Say("ok, dropped")
		}
		if r, err := t.Call("get_weather", map[string]any{"city": "Paris"}); err == nil && !r.IsError {
			return sdk.StopReasonEndTurn, t.Say("weather=" + r.Text)
		}
		canceled <- t.Session.ID
		<-t.Ctx.Done()
		return sdk.StopReasonCancelled, nil
	})
	chat := func(msgs []any) map[string]any {
		status, out := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
		if status != 200 {
			t.Fatalf("status %d: %v", status, out)
		}
		return out
	}
	a, b := []any{user("weather in Paris")}, []any{user("weather in Paris")}
	a1, b1 := chat(a), chat(b)
	ids := e.agent.Sessions()
	if len(ids) != 2 {
		t.Fatalf("expected two live sessions: %v", ids)
	}
	b = append(b, message(t, b1), user("never mind"))
	if got := message(t, chat(b))["content"]; got != "ok, dropped" {
		t.Fatalf("cancel response: %v", got)
	}
	if got := <-canceled; got != ids[1] {
		t.Errorf("canceled chat %s instead of chat %s", got, ids[1])
	}
	aID := as[string](t, toolCalls(t, a1)[0]["id"])
	a = append(a, message(t, a1), toolResult(aID, "17"))
	if got := message(t, chat(a))["content"]; got != "weather=17" {
		t.Errorf("unrelated tool no longer waited: %v", got)
	}
}

// TestRenamedCallIDsOfIdenticalChats: two identical chats wait on a tool call
// and Droid answers one under an id of its own. The gateway cannot tell which
// chat it is, so a fresh session takes it and the other chat keeps waiting.
func TestRenamedCallIDsOfIdenticalChats(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(weatherAgent)
	chat := func(msgs []any) map[string]any {
		status, out := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
		if status != 200 {
			t.Fatalf("status %d: %v", status, out)
		}
		return out
	}
	a, b := []any{user("weather in Paris")}, []any{user("weather in Paris")}
	a1, b1 := chat(a), chat(b)
	waiting := e.agent.Sessions()
	if len(waiting) != 2 {
		t.Fatalf("expected two live sessions: %v", waiting)
	}
	const droidID = "call_f58cde07358238f9_0"
	echoed := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
		"id": droidID, "type": "function",
		"function": map[string]any{"name": "get_weather", "arguments": as[map[string]any](t, toolCalls(t, b1)[0]["function"])["arguments"]},
	}}}
	b = append(b, echoed, toolResult(droidID, "B17"))
	b2 := chat(b)
	// The fresh session replays the chat and asks for the weather again.
	if finish(t, b2) != "tool_calls" || len(e.agent.Sessions()) != 3 {
		t.Fatalf("want a fresh session asking for the tool again: %v, sessions %v", b2, e.agent.Sessions())
	}
	for _, id := range waiting {
		if n := len(e.agent.PromptsOf(id)); n != 1 {
			t.Errorf("session %s was prompted again: %d prompts", id, n)
		}
	}

	aID := as[string](t, toolCalls(t, a1)[0]["id"])
	a = append(a, message(t, a1), toolResult(aID, "A17"))
	if got := message(t, chat(a))["content"]; got != "Weather: Paris=A17(error=false)" {
		t.Errorf("chat A lost its waiting call: %v", got)
	}
	b = append(b, message(t, b2), toolResult(as[string](t, toolCalls(t, b2)[0]["id"]), "B18"))
	if got := message(t, chat(b))["content"]; got != "Weather: Paris=B18(error=false)" {
		t.Errorf("chat B: %v", got)
	}
}

// TestEvictedChatDoesNotJoinItsTwin: two identical chats wait on a tool call
// and the first is evicted (parked). Its follow-up echoes ids this gateway
// issued, so it must resume its own session and not land in the twin's
// waiting turn.
func TestEvictedChatDoesNotJoinItsTwin(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.MaxSessions = 2 })
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		text := t.Text()
		switch {
		case strings.Contains(text, "boom"):
			return "", errors.New("boom")
		case strings.Contains(text, "never mind"):
			return sdk.StopReasonEndTurn, t.Say("ok, dropped")
		case strings.Contains(text, "weather in"):
			r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
			if err != nil {
				return "", err
			}
			return sdk.StopReasonEndTurn, t.Say("weather=" + r.Text)
		}
		return sdk.StopReasonEndTurn, t.Say("echo: " + text)
	})
	chat := func(msgs []any) map[string]any {
		status, out := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs})
		if status != 200 {
			t.Fatalf("status %d: %v", status, out)
		}
		return out
	}
	a, b := []any{user("weather in Paris")}, []any{user("weather in Paris")}
	a1, b1 := chat(a), chat(b)
	ids := e.agent.Sessions()
	if len(ids) != 2 {
		t.Fatalf("expected two live sessions: %v", ids)
	}
	// A third chat evicts A, the least recently used. Its prompt fails, so it
	// leaves no session behind and the follow-up below does not evict B.
	if status, _ := e.chat(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": []any{user("boom")}}); status == 200 {
		t.Fatal("the failing chat must not succeed")
	}
	eventually(t, 5*time.Second, "A evicted", func() bool { return e.app.Sessions.Len() == 1 })

	a = append(a, message(t, a1), user("never mind"))
	if got := message(t, chat(a))["content"]; got != "ok, dropped" {
		t.Fatalf("follow-up of the evicted chat: %v", got)
	}
	if n := len(e.agent.PromptsOf(ids[1])); n != 1 {
		t.Fatalf("the twin's session received the follow-up: %d prompts", n)
	}
	if !slices.Equal(e.agent.Resumed(), ids[:1]) {
		t.Fatalf("the evicted chat must resume its own session: resumed %v, want %v", e.agent.Resumed(), ids[:1])
	}

	bID := as[string](t, toolCalls(t, b1)[0]["id"])
	b = append(b, message(t, b1), toolResult(bID, "17"))
	if got := message(t, chat(b))["content"]; got != "weather=17" {
		t.Errorf("the twin's waiting call was lost: %v", got)
	}
}

// TestFollowUpAfterAcceptedEmptyReply: Droid takes an empty reply when its
// retry gets one too, then leaves it out of every later request.
func TestFollowUpAfterAcceptedEmptyReply(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		switch text := t.Text(); {
		case strings.Contains(text, "<conversation>"):
			return sdk.StopReasonEndTurn, t.Say("replayed")
		case strings.Contains(text, "hello"), strings.Contains(text, "did not accept your last reply"):
			return sdk.StopReasonEndTurn, t.Say("\n")
		default:
			return sdk.StopReasonEndTurn, t.Say("echo: " + text)
		}
	})
	msgs := []any{
		map[string]any{"role": "system", "content": "You are Droid."},
		user("hello"),
	}
	body := func() map[string]any { return map[string]any{"model": "mock-1", "messages": msgs} }
	for range 2 {
		if status, out := e.chat(body()); status != 200 || message(t, out)["content"] != "\n" {
			t.Fatalf("%d %v", status, out)
		}
	}
	msgs = append(msgs, user("thanks"), notice(droidNotice))
	status, follow := e.chat(body())
	if status != 200 || !strings.HasPrefix(as[string](t, message(t, follow)["content"]), "echo: ") {
		t.Fatalf("follow-up: %d %v", status, follow)
	}
	ids := e.agent.Sessions()
	if len(ids) != 1 || len(e.agent.PromptsOf(ids[0])) != 3 {
		t.Fatalf("follow-up did not reuse the session: %v", ids)
	}
	if p := promptText(e.agent.PromptsOf(ids[0])[2]); strings.Contains(p, "hello") {
		t.Fatalf("history was re-sent: %q", p)
	}
}

// TestStreamedArgumentsKeepCharacters: a fragment boundary that falls inside
// a multibyte character must not split it.
func TestStreamedArgumentsKeepCharacters(t *testing.T) {
	e := newEnv(t, nil)
	city := strings.Repeat("a", 38) + "é" + strings.Repeat("č", 30)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
		_, err := t.Call("get_weather", map[string]any{"city": city})
		return sdk.StopReasonEndTurn, err
	})
	s := e.stream(map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": []any{user("weather")}})
	_, calls, reason, _ := s.assemble(t)
	if reason != "tool_calls" || len(calls) != 1 {
		t.Fatalf("missing tool call: %s %v", reason, calls)
	}
	var args struct {
		City string `json:"city"`
	}
	if err := json.Unmarshal([]byte(as[string](t, calls[0]["arguments"])), &args); err != nil {
		t.Fatal(err)
	}
	if args.City != city {
		t.Fatalf("stream changed %q to %q", city, args.City)
	}
}

// toolImages is the user message Droid's Chat Completions serializer adds
// after the tool messages for each result that returned images.
func toolImages(urls ...string) map[string]any {
	parts := []any{map[string]any{"type": "text", "text": "Image content from tool result:"}}
	for _, u := range urls {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u, "detail": "auto"}})
	}
	return map[string]any{"role": "user", "content": parts}
}

// pngURL is a data: URL of a PNG image whose bytes are data.
func pngURL(data string) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(data))
}

// imageText lists a tool result's images as mime:data.
func imageText(r acptest.ToolResult) string {
	parts := make([]string, 0, len(r.Images))
	for _, img := range r.Images {
		parts = append(parts, img.MIMEType+":"+string(img.Data))
	}
	return strings.Join(parts, ",")
}

// TestToolResultImages is what Droid sends for a tool that returned images:
// the tool message with the result's text ("" for images only), then a user
// message with the images. The waiting call must get both, and the turn
// must go on.
func TestToolResultImages(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, c := range []struct {
			text   string
			images int
		}{{"screenshot captured", 1}, {"", 3}} {
			t.Run(fmt.Sprintf("stream=%v/images=%d", streaming, c.images), func(t *testing.T) {
				e := newEnv(t, nil)
				results := make(chan acptest.ToolResult, 1)
				e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
					if strings.Contains(t.Text(), "Image content from tool result:") {
						return sdk.StopReasonEndTurn, t.Say("new prompt")
					}
					r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
					if err != nil {
						r = acptest.ToolResult{Text: err.Error(), IsError: true}
					}
					results <- r
					return sdk.StopReasonEndTurn, t.Say("native result=" + r.Text)
				})
				msgs := []any{user("inspect screenshot")}
				body := func() map[string]any {
					return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
				}
				_, r1 := e.chat(body())
				calls := toolCalls(t, r1)
				if len(calls) != 1 {
					t.Fatalf("calls: %v", r1)
				}
				var urls, want []string
				for i := range c.images {
					urls = append(urls, pngURL(fmt.Sprint("png-", i)))
					want = append(want, fmt.Sprint("image/png:png-", i))
				}
				msgs = append(msgs, message(t, r1), toolResult(as[string](t, calls[0]["id"]), c.text), toolImages(urls...))
				var got string
				if streaming {
					s := e.stream(body())
					if s.status != 200 {
						t.Fatalf("%d %v", s.status, s.errors)
					}
					got, _, _, _ = s.assemble(t)
				} else {
					status, r2 := e.chat(body())
					if status != 200 {
						t.Fatalf("%d %v", status, r2)
					}
					got = as[string](t, message(t, r2)["content"])
				}
				r := <-results
				if r.IsError || r.Text != c.text || imageText(r) != strings.Join(want, ",") {
					t.Fatalf("tool result: %+v", r)
				}
				if got != "native result="+c.text {
					t.Fatalf("reply: %q", got)
				}
				if ids := e.agent.Sessions(); len(ids) != 1 || len(e.agent.PromptsOf(ids[0])) != 1 {
					t.Fatalf("the turn must continue, not restart: %v", ids)
				}
			})
		}
	}
}

// TestToolResultImagesWithOtherInput: what follows the tool messages decides
// whether the turn goes on. A Droid notice joins the last result as text
// does; a user's own image upload is new input that cancels the turn, image
// messages and all.
func TestToolResultImagesWithOtherInput(t *testing.T) {
	upload := map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "look at this"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": pngURL("upload")}},
	}}
	for name, c := range map[string]struct {
		after []any
		want  string // the reply
	}{
		"droid notice":                  {[]any{toolImages(pngURL("a")), notice(droidNotice)}, "native images=image/png:a notice=true"},
		"user upload":                   {[]any{upload}, "new turn images=1"},
		"image message, then an upload": {[]any{toolImages(pngURL("a")), upload}, "new turn images=2"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			results := make(chan acptest.ToolResult, 1)
			e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) {
				if strings.Contains(t.Text(), "look at this") {
					n := 0
					for _, b := range t.Prompt {
						if b.Image != nil {
							n++
						}
					}
					return sdk.StopReasonEndTurn, t.Say(fmt.Sprintf("new turn images=%d", n))
				}
				r, err := t.Call("get_weather", map[string]any{"city": "Paris"})
				if err != nil {
					r = acptest.ToolResult{Text: err.Error(), IsError: true}
				}
				results <- r
				if r.IsError {
					<-t.Ctx.Done()
					return sdk.StopReasonCancelled, nil
				}
				return sdk.StopReasonEndTurn, t.Say(fmt.Sprintf("native images=%s notice=%v", imageText(r), strings.Contains(r.Text, "Background task completed")))
			})
			msgs := []any{user("inspect screenshot")}
			body := func() map[string]any {
				return map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
			}
			_, r1 := e.chat(body())
			calls := toolCalls(t, r1)
			if len(calls) != 1 {
				t.Fatalf("calls: %v", r1)
			}
			msgs = append(msgs, message(t, r1), toolResult(as[string](t, calls[0]["id"]), "screenshot captured"))
			msgs = append(msgs, c.after...)
			status, r2 := e.chat(body())
			if status != 200 || message(t, r2)["content"] != c.want {
				t.Fatalf("want %q: %d %v", c.want, status, r2)
			}
			if r := <-results; r.IsError != strings.HasPrefix(c.want, "new turn") {
				t.Fatalf("tool result: %+v", r)
			}
		})
	}
}

// runtimeKeeps is how much of one user message agy 1.5.18 reads; the gateway
// keeps each prompt's text under this.
const (
	runtimeKeeps = 191_500
	promptCap    = 188_000
)

func textSize(blocks []sdk.ContentBlock) int {
	n := 0
	for _, b := range blocks {
		if b.Text != nil {
			n += len(b.Text.Text)
		}
	}
	return n
}

// TestReplayLeavesRoomForNewInput: the runtime cuts a message at its end,
// where the new input is, so a replay must leave room for it.
func TestReplayLeavesRoomForNewInput(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) { return sdk.StopReasonEndTurn, t.Say("ok") })
	filler := strings.Repeat("0123456789abcde\n", 17*64)
	msgs := []any{user("first")}
	for range 9 {
		msgs = append(msgs, map[string]any{"role": "assistant", "content": "ok"}, user(filler))
	}
	input := strings.Repeat("x", 40*1024) + "\nQUESTION-AT-THE-END"
	msgs = append(msgs, map[string]any{"role": "assistant", "content": "ok"}, user(input))
	status, reply := e.chat(map[string]any{"model": "mock-1-low", "messages": msgs})
	if status != 200 {
		t.Fatalf("%d %v", status, reply)
	}
	blocks := e.agent.PromptsOf(e.agent.Sessions()[0])[0]
	p := promptText(blocks)
	if i := strings.Index(p, "QUESTION-AT-THE-END"); i < 0 || i > runtimeKeeps {
		t.Fatalf("the user's question starts at byte %d of a %d-byte prompt; the runtime keeps only the first %d bytes", i, len(p), runtimeKeeps)
	}
	if !strings.Contains(p, input) || !strings.Contains(p, "<conversation>") || !strings.Contains(p, "earlier messages omitted]") || !strings.Contains(p, "New input follows.\n\n"+strings.Repeat("x", 100)) {
		t.Fatalf("the whole input and a trimmed replay were expected: %d bytes", len(p))
	}
	if n := textSize(blocks); n > promptCap {
		t.Fatalf("prompt text is %d bytes, over %d", n, promptCap)
	}
}

// TestHugeInputIsCutInTheMiddle: a tool result far over the runtime's cut
// keeps its start and its end, and the user's question after it survives.
func TestHugeInputIsCutInTheMiddle(t *testing.T) {
	for name, jsonObject := range map[string]bool{"text": false, "json_object": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) { return sdk.StopReasonEndTurn, t.Say("{}") })
			result := "START-" + strings.Repeat("é€", 100_000) + "-END" // 500 KB, no cut falls between characters by luck
			msgs := []any{
				user("go"),
				map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "get_weather", "arguments": "{}"}}}},
				toolResult("call_1", result),
				user("QUESTION-AT-THE-END"),
			}
			body := map[string]any{"model": "mock-1", "tools": []any{weatherTool}, "messages": msgs}
			if jsonObject {
				body["response_format"] = map[string]any{"type": "json_object"}
			}
			if status, reply := e.chat(body); status != 200 {
				t.Fatalf("%d %v", status, reply)
			}
			blocks := e.agent.PromptsOf(e.agent.Sessions()[0])[0]
			p := promptText(blocks)
			for _, want := range []string{"START-", "-END", "QUESTION-AT-THE-END", "[the gateway cut ", "bytes here: the runtime reads at most 188000 bytes per message]", "[2 earlier messages omitted]"} {
				if !strings.Contains(p, want) {
					t.Fatalf("the prompt lacks %q", want)
				}
			}
			if n := textSize(blocks); n > promptCap {
				t.Fatalf("prompt text is %d bytes, over %d", n, promptCap)
			}
			if !utf8.ValidString(p) {
				t.Fatal("a cut split a character")
			}
			if jsonObject != strings.Contains(p, "Reply with exactly one JSON object") {
				t.Fatalf("the JSON instruction must survive the cut exactly when asked for (json_object %v)", jsonObject)
			}
		})
	}
}

// TestHugeFirstMessageSendsNoReplay: a fresh conversation has nothing to
// replay, and its one huge message still fits.
func TestHugeFirstMessageSendsNoReplay(t *testing.T) {
	e := newEnv(t, nil)
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) { return sdk.StopReasonEndTurn, t.Say("ok") })
	input := strings.Repeat("0123456789", 30_000) + "\nQUESTION-AT-THE-END"
	if status, reply := e.chat(map[string]any{"model": "mock-1", "messages": []any{user(input)}}); status != 200 {
		t.Fatalf("%d %v", status, reply)
	}
	blocks := e.agent.PromptsOf(e.agent.Sessions()[0])[0]
	p := promptText(blocks)
	if strings.Contains(p, "<conversation>") || !strings.HasPrefix(p, "0123456789") || !strings.HasSuffix(p, "QUESTION-AT-THE-END") || textSize(blocks) > promptCap {
		t.Fatalf("a %d-byte prompt: replay %v, cap %d", len(p), strings.Contains(p, "<conversation>"), promptCap)
	}
}

// TestPatchedHarnessDoesNotCapPrompts: the harness patch lifts the runtime's
// cut of one message, so the input stays whole and the replay is limited by
// the replay budget alone.
func TestPatchedHarnessDoesNotCapPrompts(t *testing.T) {
	const budget = 100_000
	e := newEnv(t, func(c *config.Config) {
		c.HarnessPatchCmd = []string{"patch"}
		c.ReplayBudget = budget
	})
	e.agent.OnPrompt(func(t *acptest.Turn) (sdk.StopReason, error) { return sdk.StopReasonEndTurn, t.Say("ok") })
	filler := strings.Repeat("0123456789abcde\n", 1024)
	msgs := []any{user("first")}
	for range 20 {
		msgs = append(msgs, map[string]any{"role": "assistant", "content": "ok"}, user(filler))
	}
	input := "START-" + strings.Repeat("x", 300_000) + "-QUESTION-AT-THE-END"
	msgs = append(msgs, map[string]any{"role": "assistant", "content": "ok"}, user(input))
	if status, reply := e.chat(map[string]any{"model": "mock-1", "messages": msgs}); status != 200 {
		t.Fatalf("%d %v", status, reply)
	}
	p := promptText(e.agent.PromptsOf(e.agent.Sessions()[0])[0])
	if !strings.Contains(p, input) || strings.Contains(p, "[the gateway cut ") {
		t.Fatalf("the input was cut: %d bytes", len(p))
	}
	if replay := len(p) - len(input); replay > budget+1000 || replay < budget/2 || !strings.Contains(p, "earlier messages omitted]") {
		t.Fatalf("the replay should fill the budget of %d bytes and no more: %d bytes", budget, replay)
	}
}

// TestShutdownPurgesSessionsThatWereClosed: the gateway exits only after it
// has deleted the runtime's files of the sessions it closed.
func TestShutdownPurgesSessionsThatWereClosed(t *testing.T) {
	e := newEnv(t, nil)
	if status, out := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("hello")}}); status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	kept := e.agent.Sessions()[0]
	// A request that fails closes its session for good.
	e.agent.OnPrompt(func(*acptest.Turn) (sdk.StopReason, error) { return "", errors.New("boom") })
	if status, _ := e.chat(map[string]any{"model": "mock-1", "messages": []any{user("break")}}); status == 200 {
		t.Fatal("want an error")
	}
	e.stop()
	files, _ := filepath.Glob(e.stateFile("*"))
	if !slices.Equal(files, []string{e.stateFile(kept)}) {
		t.Fatalf("after shutdown only the live session's files remain: %v", files)
	}
}
