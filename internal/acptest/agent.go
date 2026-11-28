// Package acptest is a scripted ACP agent standing in for the Antigravity
// runtime in tests. It speaks real ACP over in-memory pipes and calls the
// gateway's tool bridge over real MCP Streamable HTTP, the way the runtime
// does.
package acptest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sujoshua/agy-gateway/internal/acp"
)

// PromptFunc scripts one session/prompt turn.
type PromptFunc func(t *Turn) (sdk.StopReason, error)

// Agent is a fake ACP runtime. Set Prompt before the gateway sends prompts.
//
// Like the real runtime it keeps a session's state after session/close and
// after its process ends, until the session's conversation files are
// deleted: session/resume works for any session whose file is still there.
// SetHome says where those files are.
type Agent struct {
	mu       sync.Mutex
	prompt   PromptFunc
	conn     *sdk.AgentSideConnection
	kill     func()
	starts   int
	nextID   int
	home     string // the runtime's HOME, "" keeps sessions in memory only
	sessions map[string]*Session
	closed   []string
	resumed  []string
	calls    atomic.Int64

	signedOut bool
	authURLs  chan string
	auths     int
}

// Session is the agent's view of one ACP session.
type Session struct {
	ID         string
	SystemText string
	Model      string
	Level      string
	Prompts    [][]sdk.ContentBlock

	servers []sdk.McpServer
	open    bool
	cancel  context.CancelFunc
	mcp     *mcp.ClientSession
}

// New returns an agent whose turns reply "ok".
func New() *Agent {
	a := &Agent{sessions: map[string]*Session{}}
	a.prompt = func(t *Turn) (sdk.StopReason, error) {
		return sdk.StopReasonEndTurn, t.Say("ok")
	}
	return a
}

// SetHome sets the runtime's HOME. A session's conversation file is then
// <home>/.gemini/antigravity-cli/conversations/<id>.db, where the gateway
// deletes it when it purges the session, and session/resume fails without it.
func (a *Agent) SetHome(home string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.home = home
}

// stateFile is where the session's conversation is kept; "" without a home.
func (a *Agent) stateFile(id string) string {
	if a.home == "" {
		return ""
	}
	return filepath.Join(a.home, ".gemini", "antigravity-cli", "conversations", id+".db")
}

// OnPrompt replaces the turn script.
func (a *Agent) OnPrompt(f PromptFunc) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prompt = f
}

// Starter launches the agent on fresh pipes, like starting the process.
func (a *Agent) Starter() acp.Starter {
	return func(context.Context) (*acp.Process, error) {
		clientR, agentW := io.Pipe()
		agentR, clientW := io.Pipe()
		conn := sdk.NewAgentSideConnection(a, agentW, agentR)
		authURLs := make(chan string, 1)
		done := make(chan struct{})
		var once sync.Once
		kill := func() {
			once.Do(func() {
				_ = clientW.Close()
				_ = agentW.Close()
				_ = clientR.Close()
				_ = agentR.Close()
				close(done)
			})
		}
		a.mu.Lock()
		a.conn, a.kill, a.authURLs = conn, kill, authURLs
		a.starts++
		// A new process holds no session open.
		for _, s := range a.sessions {
			s.open = false
			s.mcp = nil
		}
		a.mu.Unlock()
		return &acp.Process{Stdin: clientW, Stdout: clientR, Done: done, Kill: kill, AuthURLs: authURLs}, nil
	}
}

// Crash kills the running agent process.
func (a *Agent) Crash() {
	a.mu.Lock()
	kill := a.kill
	a.mu.Unlock()
	if kill != nil {
		kill()
	}
}

// Starts counts process starts.
func (a *Agent) Starts() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.starts
}

// Session returns a session by id, open or closed.
func (a *Agent) Session(id string) *Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id]
}

// Sessions returns the ids of sessions that are open.
func (a *Agent) Sessions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var ids []string
	for id, s := range a.sessions {
		if s.open {
			ids = append(ids, id)
		}
	}
	// Creation order: "sess-N" with N increasing.
	slices.SortFunc(ids, func(x, y string) int { return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y)) })
	return ids
}

// Closed returns the ids passed to session/close.
func (a *Agent) Closed() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.closed...)
}

// Created counts the sessions made by session/new, the one model discovery
// makes included.
func (a *Agent) Created() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nextID
}

// Resumed returns the ids passed to session/resume.
func (a *Agent) Resumed() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.resumed...)
}

// ServersOf returns the MCP servers a session was last given, by session/new
// or session/resume.
func (a *Agent) ServersOf(id string) []sdk.McpServer {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[id]; s != nil {
		return append([]sdk.McpServer(nil), s.servers...)
	}
	return nil
}

// PromptsOf returns a copy of the prompts a session received.
func (a *Agent) PromptsOf(id string) [][]sdk.ContentBlock {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[id]; s != nil {
		return append([][]sdk.ContentBlock(nil), s.Prompts...)
	}
	return nil
}

// ToolCalls counts MCP tools/call requests the agent made.
func (a *Agent) ToolCalls() int { return int(a.calls.Load()) }

var _ sdk.Agent = (*Agent)(nil)

// Initialize implements sdk.Agent.
func (*Agent) Initialize(context.Context, sdk.InitializeRequest) (sdk.InitializeResponse, error) {
	return sdk.InitializeResponse{
		ProtocolVersion:   sdk.ProtocolVersionNumber,
		AgentCapabilities: sdk.AgentCapabilities{McpCapabilities: sdk.McpCapabilities{Http: true}},
		AgentInfo:         &sdk.Implementation{Name: "acptest", Version: "1"},
	}, nil
}

// SignOut makes the agent start signed out, like a runtime with no stored
// credentials: session/new fails until authenticate completes.
func (a *Agent) SignOut() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.signedOut = true
}

// Authentications counts authenticate requests.
func (a *Agent) Authentications() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.auths
}

// Authenticate implements sdk.Agent. Signed out, it behaves like the
// runtime's OAuth flow: it reports an authorize URL whose redirect_uri is a
// loopback listener, and completes when that listener is called.
func (a *Agent) Authenticate(ctx context.Context, _ sdk.AuthenticateRequest) (sdk.AuthenticateResponse, error) {
	a.mu.Lock()
	a.auths++
	signedOut, urls := a.signedOut, a.authURLs
	a.mu.Unlock()
	if !signedOut {
		return sdk.AuthenticateResponse{}, nil
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return sdk.AuthenticateResponse{}, err
	}
	called := make(chan struct{})
	var once sync.Once
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("code") == "" {
			http.Error(w, "missing code", http.StatusBadRequest)
			return
		}
		once.Do(func() { close(called) })
		// The runtime redirects to a "signed in" page; it must not be followed.
		http.Redirect(w, r, "http://203.0.113.1/signed-in", http.StatusFound)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	redirect := "http://" + ln.Addr().String() + "/"
	urls <- "https://accounts.google.com/o/oauth2/v2/auth?state=s&redirect_uri=" + url.QueryEscape(redirect)
	select {
	case <-called:
	case <-ctx.Done():
		return sdk.AuthenticateResponse{}, ctx.Err()
	}
	a.mu.Lock()
	a.signedOut = false
	a.mu.Unlock()
	return sdk.AuthenticateResponse{}, nil
}

// Logout implements sdk.Agent.
func (*Agent) Logout(context.Context, sdk.LogoutRequest) (sdk.LogoutResponse, error) {
	return sdk.LogoutResponse{}, errors.New("acptest: logout is never expected")
}

// ListSessions implements sdk.Agent.
func (*Agent) ListSessions(context.Context, sdk.ListSessionsRequest) (sdk.ListSessionsResponse, error) {
	return sdk.ListSessionsResponse{}, nil
}

// SetSessionMode implements sdk.Agent.
func (*Agent) SetSessionMode(context.Context, sdk.SetSessionModeRequest) (sdk.SetSessionModeResponse, error) {
	return sdk.SetSessionModeResponse{}, nil
}

func configOptions() []sdk.SessionConfigOption {
	sel := func(id string, cat sdk.SessionConfigOptionCategory, values ...string) sdk.SessionConfigOption {
		opts := sdk.SessionConfigSelectOptionsUngrouped{}
		for _, v := range values {
			opts = append(opts, sdk.SessionConfigSelectOption{Name: v, Value: sdk.SessionConfigValueId(v)})
		}
		o := sdk.NewSessionConfigOptionSelect(sdk.SessionConfigValueId(values[0]), sdk.SessionConfigSelectOptions{Ungrouped: &opts})
		o.Select.Id, o.Select.Name, o.Select.Category = sdk.SessionConfigId(id), id, &cat
		return o
	}
	return []sdk.SessionConfigOption{
		sel("model", sdk.SessionConfigOptionCategoryModel, "mock-1"),
		sel("thinking_level", sdk.SessionConfigOptionCategoryThoughtLevel, "low", "high"),
	}
}

// NewSession implements sdk.Agent.
func (a *Agent) NewSession(_ context.Context, p sdk.NewSessionRequest) (sdk.NewSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.signedOut {
		return sdk.NewSessionResponse{}, sdk.NewAuthRequired(map[string]any{"error": "not signed in"})
	}
	a.nextID++
	id := fmt.Sprintf("sess-%d", a.nextID)
	s := &Session{ID: id, servers: p.McpServers, open: true}
	if sys, ok := dig(p.Meta, "antigravity", "systemPrompt", "append").(string); ok {
		s.SystemText = sys
	}
	if f := a.stateFile(id); f != "" {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			return sdk.NewSessionResponse{}, err
		}
		if err := os.WriteFile(f, []byte("conversation"), 0o600); err != nil {
			return sdk.NewSessionResponse{}, err
		}
	}
	a.sessions[id] = s
	return sdk.NewSessionResponse{
		SessionId:     sdk.SessionId(id),
		ConfigOptions: configOptions(),
		Meta:          map[string]any{"antigravity": map[string]any{"tier": map[string]any{"name": "Mock Tier"}}},
	}, nil
}

// ResumeSession implements sdk.Agent.
func (a *Agent) ResumeSession(_ context.Context, p sdk.ResumeSessionRequest) (sdk.ResumeSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[string(p.SessionId)]
	if s == nil {
		return sdk.ResumeSessionResponse{}, sdk.NewInvalidParams(map[string]any{"error": "unknown session"})
	}
	if f := a.stateFile(s.ID); f != "" {
		if _, err := os.Stat(f); err != nil {
			return sdk.ResumeSessionResponse{}, sdk.NewInvalidParams(map[string]any{"error": "no stored conversation"})
		}
	}
	if st, err := os.Stat(p.Cwd); err != nil || !st.IsDir() {
		return sdk.ResumeSessionResponse{}, sdk.NewInvalidParams(map[string]any{"error": "cwd does not exist"})
	}
	a.resumed = append(a.resumed, s.ID)
	s.servers = p.McpServers
	s.open = true
	s.Model, s.Level = "", "" // the runtime starts a resumed session on its defaults
	if s.mcp != nil {
		_ = s.mcp.Close()
	}
	s.mcp = nil // the old MCP connection belonged to the process or the closed session
	return sdk.ResumeSessionResponse{ConfigOptions: configOptions()}, nil
}

// CloseSession implements sdk.Agent. The session's state stays, so it can
// be resumed.
func (a *Agent) CloseSession(_ context.Context, p sdk.CloseSessionRequest) (sdk.CloseSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[string(p.SessionId)]; s != nil {
		if s.mcp != nil {
			_ = s.mcp.Close()
			s.mcp = nil
		}
		s.open = false
	}
	a.closed = append(a.closed, string(p.SessionId))
	return sdk.CloseSessionResponse{}, nil
}

// SetSessionConfigOption implements sdk.Agent.
func (a *Agent) SetSessionConfigOption(_ context.Context, p sdk.SetSessionConfigOptionRequest) (sdk.SetSessionConfigOptionResponse, error) {
	v := p.ValueId
	if v == nil {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams(map[string]any{"error": "want a value id"})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[string(v.SessionId)]
	if s == nil || !s.open {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams(map[string]any{"error": "unknown session"})
	}
	switch v.ConfigId {
	case "model":
		s.Model = string(v.Value)
	case "thinking_level":
		s.Level = string(v.Value)
	}
	return sdk.SetSessionConfigOptionResponse{ConfigOptions: configOptions()}, nil
}

// Cancel implements sdk.Agent.
func (a *Agent) Cancel(_ context.Context, p sdk.CancelNotification) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessions[string(p.SessionId)]; s != nil && s.cancel != nil {
		s.cancel()
	}
	return nil
}

// Prompt implements sdk.Agent.
func (a *Agent) Prompt(ctx context.Context, p sdk.PromptRequest) (sdk.PromptResponse, error) {
	a.mu.Lock()
	s := a.sessions[string(p.SessionId)]
	if s == nil || !s.open {
		a.mu.Unlock()
		return sdk.PromptResponse{}, sdk.NewInvalidParams(map[string]any{"error": "unknown session"})
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.cancel = cancel
	s.Prompts = append(s.Prompts, p.Prompt)
	f, conn := a.prompt, a.conn
	a.mu.Unlock()

	t := &Turn{Ctx: ctx, Session: s, Prompt: p.Prompt, agent: a, conn: conn}
	stop, err := f(t)
	// A canceled turn ends with the canceled stop reason, as ACP requires,
	// whatever the script was doing when it noticed.
	if ctx.Err() != nil {
		return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled, Usage: t.usage()}, nil
	}
	if err != nil {
		return sdk.PromptResponse{}, err
	}
	if err := t.modelCall(); err != nil { // the call that wrote the final answer
		return sdk.PromptResponse{}, err
	}
	return sdk.PromptResponse{StopReason: stop, Usage: t.usage()}, nil
}

// Turn is one running prompt, handed to the PromptFunc.
type Turn struct {
	Ctx     context.Context
	Session *Session
	Prompt  []sdk.ContentBlock

	agent  *Agent
	conn   *sdk.AgentSideConnection
	n      atomic.Int64
	output atomic.Int64
	noUse  atomic.Bool
	noCtx  atomic.Bool
	models atomic.Int64 // model calls made so far
}

// Text joins the prompt's text blocks.
func (t *Turn) Text() string {
	var b strings.Builder
	for _, c := range t.Prompt {
		if c.Text != nil {
			b.WriteString(c.Text.Text)
		}
	}
	return b.String()
}

// NoUsage makes the turn report no token usage.
func (t *Turn) NoUsage() { t.noUse.Store(true) }

// NoContextUpdates makes the turn send no usage_update, only the usage that
// ends the prompt.
func (t *Turn) NoContextUpdates() { t.noCtx.Store(true) }

// modelCall accounts for one model call and, like the runtime, reports the
// size of the context after it with a usage_update. The first call's context
// is 100 tokens and each further call adds 10.
func (t *Turn) modelCall() error {
	i := int(t.models.Add(1)) - 1
	if t.noUse.Load() || t.noCtx.Load() {
		return nil
	}
	return t.update(sdk.SessionUpdate{UsageUpdate: &sdk.SessionUsageUpdate{SessionUpdate: "usage_update", Used: 100 + 10*i, Size: 1_000_000}})
}

// usage is what the runtime reports when a prompt ends, in the contract
// measured on agy 1.5.18: counts are summed over all model calls, output
// includes the thought tokens, and the total adds the cached reads. Each
// call reads 100 input tokens, 5 cached and 3 thought tokens.
func (t *Turn) usage() *sdk.Usage {
	if t.noUse.Load() {
		return nil
	}
	n := max(1, int(t.models.Load()))
	thought, cached := 3*n, 5*n
	out := int(t.output.Load()) + thought
	return &sdk.Usage{InputTokens: 100 * n, OutputTokens: out, ThoughtTokens: &thought, CachedReadTokens: &cached, TotalTokens: 100*n + cached + out}
}

func (t *Turn) update(u sdk.SessionUpdate) error {
	return t.conn.SessionUpdate(t.Ctx, sdk.SessionNotification{SessionId: sdk.SessionId(t.Session.ID), Update: u})
}

// Say streams an agent message chunk.
func (t *Turn) Say(text string) error {
	t.output.Add(int64(len(strings.Fields(text))))
	return t.update(sdk.UpdateAgentMessageText(text))
}

// Think streams a thought chunk.
func (t *Turn) Think(text string) error { return t.update(sdk.UpdateAgentThoughtText(text)) }

// ToolResult is what a tool call returned to the agent.
type ToolResult struct {
	Text    string
	IsError bool
	Images  []*mcp.ImageContent
}

// Call runs a tool of the gateway's MCP server the way the runtime does:
// a tool_call update, a permission request, then MCP tools/call.
func (t *Turn) Call(name string, args map[string]any) (ToolResult, error) {
	id := sdk.ToolCallId(fmt.Sprintf("tc-%d", t.n.Add(1)))
	srv := t.gatewayServer()
	if srv == nil {
		return ToolResult{}, errors.New("acptest: the session has no gateway MCP server")
	}
	if err := t.modelCall(); err != nil {
		return ToolResult{}, err
	}
	meta := map[string]any{"is_mcp_tool_call": true, "mcp": map[string]any{"server": srv.Name, "tool": name}}
	if err := t.update(sdk.StartToolCall(id, srv.Name+"_"+name, sdk.WithStartRawInput(args))); err != nil {
		return ToolResult{}, err
	}
	title := srv.Name + "_" + name
	perm, err := t.conn.RequestPermission(t.Ctx, sdk.RequestPermissionRequest{
		SessionId: sdk.SessionId(t.Session.ID),
		ToolCall:  sdk.ToolCallUpdate{ToolCallId: id, Title: &title, Meta: meta},
		Options: []sdk.PermissionOption{
			{OptionId: "allow", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow"},
			{OptionId: "reject", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject"},
		},
	})
	if err != nil {
		return ToolResult{}, err
	}
	if perm.Outcome.Selected == nil || perm.Outcome.Selected.OptionId != "allow" {
		return ToolResult{}, errors.New("acptest: permission denied")
	}
	cs, err := t.mcpSession()
	if err != nil {
		return ToolResult{}, err
	}
	t.agent.calls.Add(1)
	params := &mcp.CallToolParams{Name: name, Arguments: args}
	params.SetProgressToken(string(id))
	res, err := cs.CallTool(t.Ctx, params)
	if err != nil {
		return ToolResult{}, err
	}
	var b strings.Builder
	var images []*mcp.ImageContent
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			b.WriteString(c.Text)
		case *mcp.ImageContent:
			images = append(images, c)
		}
	}
	return ToolResult{Text: b.String(), IsError: res.IsError, Images: images}, nil
}

// RequestForeignPermission asks to run a runtime-internal tool; the
// gateway must refuse it.
func (t *Turn) RequestForeignPermission(title string) (bool, error) {
	perm, err := t.conn.RequestPermission(t.Ctx, sdk.RequestPermissionRequest{
		SessionId: sdk.SessionId(t.Session.ID),
		ToolCall:  sdk.ToolCallUpdate{ToolCallId: "foreign", Title: &title},
		Options: []sdk.PermissionOption{
			{OptionId: "allow", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow"},
			{OptionId: "reject", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject"},
		},
	})
	if err != nil {
		return false, err
	}
	return perm.Outcome.Selected != nil && perm.Outcome.Selected.OptionId == "allow", nil
}

func (t *Turn) mcpSession() (*mcp.ClientSession, error) {
	a := t.agent
	a.mu.Lock()
	s := t.Session
	if s.mcp != nil {
		cs := s.mcp
		a.mu.Unlock()
		return cs, nil
	}
	a.mu.Unlock()
	srv := t.gatewayServer()
	if srv == nil {
		return nil, errors.New("acptest: the session has no gateway MCP server")
	}
	hdr := http.Header{}
	for _, h := range srv.Headers {
		hdr.Set(h.Name, h.Value)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "acptest", Version: "1"}, nil)
	cs, err := client.Connect(context.WithoutCancel(t.Ctx), &mcp.StreamableClientTransport{
		Endpoint:   srv.Url,
		HTTPClient: &http.Client{Transport: headerTransport{hdr}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	s.mcp = cs
	a.mu.Unlock()
	return cs, nil
}

// gatewayServer returns the session's HTTP MCP server; the gateway
// registers at most one per session.
func (t *Turn) gatewayServer() *sdk.McpServerHttpInline {
	t.agent.mu.Lock()
	defer t.agent.mu.Unlock()
	for _, m := range t.Session.servers {
		if m.Http != nil {
			return m.Http
		}
	}
	return nil
}

type headerTransport struct{ h http.Header }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	maps.Copy(r.Header, h.h)
	return http.DefaultTransport.RoundTrip(r)
}

func dig(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}
