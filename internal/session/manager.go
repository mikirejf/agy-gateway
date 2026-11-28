// Package session maps stateless OpenAI chat requests onto long-lived ACP
// runtime sessions. A conversation is found again either by the tool call
// ids the gateway issued or by the longest recorded message prefix, so no
// custom headers are needed and earlier history is not re-sent.
package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acp"
	"github.com/sujoshua/agy-gateway/internal/bridge"
	"github.com/sujoshua/agy-gateway/internal/openai"
)

// Options configures a Manager.
type Options struct {
	Runtime *acp.Runtime
	Bridge  *bridge.Bridge
	// BridgeURL returns the base URL of the bridge listener, e.g.
	// http://127.0.0.1:41234.
	BridgeURL     func() string
	MCPServerName string
	// TTL is the idle time after which a session is parked. Retention, which
	// must be positive, is how long after its last use a parked session is
	// kept before its files are deleted.
	TTL          time.Duration
	Retention    time.Duration
	MaxSessions  int
	ReplayBudget int
	// MaxPromptBytes caps the text of one prompt, replay included; 0 means no
	// cap. The official harness cuts a user message at about 191,500 bytes.
	MaxPromptBytes int
	// IndexPath is the file in which the manager leaves its sessions on
	// shutdown and from which it takes them back on start; empty turns it off,
	// and shutdown then deletes the sessions' state.
	IndexPath     string
	SweepInterval time.Duration
	Logger        *slog.Logger
}

// Manager owns all sessions of one runtime.
type Manager struct {
	opt Options
	log *slog.Logger
	ctx context.Context // lifetime of the gateway; turns run on it

	mu       sync.Mutex
	sessions map[string]*Session // by ACP session id
	calls    map[string]*Session // by issued tool call id
	limited  time.Time           // requests get a 429 until then

	mcpSeq atomic.Uint64 // numbers the MCP server names; create runs without mu

	closing sync.WaitGroup // sessions closed whose runtime state is still being deleted

	quotaMu sync.Mutex
	quota   *Quota // last report, guarded by quotaMu
	quotaAt time.Time
}

// NewManager creates a Manager. Route runtime updates to Dispatch and
// runtime restarts to RuntimeRestarted.
func NewManager(ctx context.Context, opt Options) *Manager {
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	if opt.SweepInterval <= 0 {
		opt.SweepInterval = time.Minute
	}
	m := &Manager{opt: opt, log: opt.Logger, ctx: ctx, sessions: map[string]*Session{}, calls: map[string]*Session{}}
	m.restore()
	return m
}

// Request is a validated chat request.
type Request struct {
	Owner      string
	Model      acp.Model
	Messages   []openai.Message
	Tools      []openai.Tool // empty when tool_choice is "none"
	EmitThinks bool
	// JSONObject asks for a final answer that is one JSON object
	// (response_format json_object).
	JSONObject bool
}

// Emitter receives response output as it is produced.
type Emitter interface {
	Text(s string) error
	Reasoning(s string) error
	// ToolCall emits the response's tool call.
	ToolCall(c *bridge.Call) error
}

// Outcome is the end of one response.
type Outcome struct {
	Content      string
	Reasoning    string
	ToolCalls    []*bridge.Call
	FinishReason string
	// Usage is nil only when the runtime reported nothing. The prompt tokens
	// are the context size after the latest model call. The completion
	// tokens are the whole turn's output, including model calls made between
	// tool results, and are known only when the turn ends: a response that
	// hands out a tool call reports 0.
	Usage *openai.Usage
}

// Partial reports whether output reached the client before an error.
type Partial struct {
	Err  *openai.Error
	Sent bool
	// keep is set for errors found before anything reached the runtime;
	// the session stays usable.
	keep bool
	// gone is set when the client disconnected: the session is kept and
	// remembers that its last reply was cut short.
	gone bool
}

// turnEndWait bounds the wait for a canceled turn to end.
const turnEndWait = 30 * time.Second

// Len returns the number of live sessions, the ones MaxSessions limits.
func (m *Manager) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions) - m.parkedLocked()
}

// Parked returns the number of parked sessions.
func (m *Manager) Parked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.parkedLocked()
}

func (m *Manager) parkedLocked() int {
	n := 0
	for _, s := range m.sessions {
		if s.parked {
			n++
		}
	}
	return n
}

// Dispatch routes a session/update notification to its session.
func (m *Manager) Dispatch(n sdk.SessionNotification) {
	m.mu.Lock()
	s := m.sessions[string(n.SessionId)]
	m.mu.Unlock()
	if s != nil {
		s.onUpdate(n)
	}
}

// RuntimeRestarted handles a runtime crash: sessions mid-turn are lost and
// closed; idle sessions are resumed from the runtime's stored state on
// their next request.
func (m *Manager) RuntimeRestarted(error) {
	m.mu.Lock()
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	var lost []*Session
	for _, s := range all {
		// The crash may have ended the turn before this runs; calls still
		// waiting for results mean it was cut short all the same.
		s.mu.Lock()
		waiting := len(s.emitted) > 0
		s.mu.Unlock()
		m.mu.Lock()
		switch {
		case s.parked: // closed in the runtime already; the next request resumes it
		case s.busy || waiting || s.currentTurn().active():
			lost = append(lost, s)
		default:
			s.needsResume = true
		}
		m.mu.Unlock()
	}
	for _, s := range lost {
		m.close(s, "runtime restarted mid-turn")
	}
}

// Run sweeps idle sessions until ctx ends, then saves the sessions for the
// next gateway and waits until the runtime state of closed ones is deleted.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.opt.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.shutdown()
			m.closing.Wait()
			return
		case <-t.C:
			m.sweep()
		}
	}
}

// sweep parks sessions idle past the TTL and purges parked ones unused for
// the retention time.
func (m *Manager) sweep() {
	now := time.Now()
	idle, expired := now.Add(-m.opt.TTL), now.Add(-m.opt.Retention)
	m.mu.Lock()
	var toPark, toPurge []*Session
	var parking []*parking
	for _, s := range m.sessions {
		switch {
		case s.busy:
		case s.parked && s.lastUsed.Before(expired):
			toPurge = append(toPurge, s)
		case !s.parked && s.lastUsed.Before(idle):
			toPark = append(toPark, s)
			parking = append(parking, m.markParked(s))
		}
	}
	m.mu.Unlock()
	for i, s := range toPark {
		m.finishPark(s, parking[i], "idle")
	}
	for _, s := range toPurge {
		m.close(s, "parked session expired")
	}
}

// parking is the state of a session being parked.
type parking struct {
	done  chan struct{}
	stale bool // the runtime does not hold the session open
}

// markParked turns an idle live session into a parked one; the caller holds
// m.mu and then calls finishPark without it.
func (m *Manager) markParked(s *Session) *parking {
	p := &parking{done: make(chan struct{}), stale: s.needsResume}
	s.parked, s.needsResume, s.parkDone = true, true, p.done
	// Counted before mu is released, so a shutdown waits for the close.
	m.closing.Add(1)
	return p
}

// finishPark cancels the session's turn and closes it in the runtime, which
// keeps its files, so the next request can resume it. Its work dir and bridge
// tenant stay.
func (m *Manager) finishPark(s *Session, p *parking, reason string) {
	m.log.Info("parking session", logSession(s.id), logReason(reason))
	t := s.currentTurn()
	ctx := context.WithoutCancel(m.ctx)
	if t.active() {
		m.opt.Runtime.Cancel(ctx, s.id)
	}
	go func() {
		defer m.closing.Done()
		defer close(p.done)
		if t != nil {
			select {
			case <-t.done:
			case <-time.After(turnEndWait):
			}
		}
		if !p.stale {
			m.opt.Runtime.CloseSession(ctx, s.id)
		}
	}()
}

// close removes a session, cancels its turn and deletes its files.
func (m *Manager) close(s *Session, reason string) {
	m.mu.Lock()
	if s.closed {
		m.mu.Unlock()
		return
	}
	s.closed = true
	open := !s.needsResume // the runtime holds the session open
	tenant := s.tenant
	delete(m.sessions, s.id)
	for id, owner := range m.calls {
		if owner == s {
			delete(m.calls, id)
		}
	}
	// Counted before mu is released, so a shutdown that no longer finds the
	// session still waits for its cleanup.
	m.closing.Add(1)
	m.mu.Unlock()
	m.log.Info("closing session", logSession(s.id), logReason(reason))
	m.opt.Bridge.Remove(tenant)
	t := s.currentTurn()
	ctx := context.WithoutCancel(m.ctx)
	if t.active() {
		m.opt.Runtime.Cancel(ctx, s.id)
	}
	go func() {
		defer m.closing.Done()
		if t != nil {
			select {
			case <-t.done:
			case <-time.After(turnEndWait):
			}
		}
		if open {
			m.opt.Runtime.CloseSession(ctx, s.id)
		}
		m.opt.Runtime.PurgeSession(s.id)
		m.opt.Runtime.RemoveWorkDir(s.workDir)
	}()
}

// Handle serves one chat request. On error, Partial.Sent tells whether the
// client already received output.
func (m *Manager) Handle(ctx context.Context, rq *Request, em Emitter) (*Outcome, *Partial) {
	if _, err := m.opt.Runtime.Conn(); err != nil {
		return nil, &Partial{Err: openai.Unavailable("%v", err)}
	}
	if at := m.Limited(); !at.IsZero() {
		return nil, &Partial{Err: openai.UsageLimit(at, time.Now())}
	}
	fps := fingerprints(rq.Messages)
	ids := resultIDs(rq.Messages) // before acquire adopts the issued ids
	s, start, retry, oerr := m.acquire(rq, fps, ids)
	if oerr != nil {
		return nil, &Partial{Err: oerr}
	}
	if s != nil {
		if oerr := m.unpark(s); oerr != nil {
			m.release(s, nil, nil, nil)
			return nil, &Partial{Err: oerr}
		}
		m.attach(s, rq)
		if err := m.prepare(ctx, s, rq); err != nil {
			m.log.Warn("cannot reuse session; starting a new one", logSession(s.id), slog.Any("err", err))
			m.release(s, nil, nil, nil)
			m.close(s, "reuse failed")
			s = nil
		}
	}
	fresh := s == nil
	if fresh {
		retry = false
		var err *openai.Error
		if s, err = m.create(ctx, rq); err != nil {
			return nil, &Partial{Err: err}
		}
		start = trailingStart(rq.Messages)
	}

	var j *jsonEmitter
	if rq.JSONObject {
		j = &jsonEmitter{next: em}
		em = j
	}
	out, p := m.serve(ctx, s, rq, start, fresh, retry, em)
	if j != nil {
		if p == nil {
			out, p = m.finishJSON(ctx, s, rq, j, out)
		} else {
			p.Sent = j.sent
		}
	}
	if p != nil {
		if p.gone {
			m.interrupt(s, fps, ids)
			return nil, p
		}
		m.release(s, nil, nil, nil)
		if !p.keep {
			m.close(s, "request failed: "+p.Err.Message)
		}
		return nil, p
	}
	m.release(s, fps, ids, out)
	return out, nil
}

// unpark makes a matched parked session live again, parking the least
// recently used idle session if the gateway is full.
func (m *Manager) unpark(s *Session) *openai.Error {
	m.mu.Lock()
	parked := s.parked
	m.mu.Unlock()
	if !parked {
		return nil
	}
	if err := m.makeRoom(); err != nil {
		return err
	}
	m.mu.Lock()
	s.parked = false
	m.mu.Unlock()
	return nil
}

// attach registers the tool server of a session restored after a restart,
// from the tools of the request that matched it: the tool set is the same, or
// the session would not have matched.
func (m *Manager) attach(s *Session, rq *Request) {
	m.mu.Lock()
	need := s.tenant == nil && len(rq.Tools) > 0
	m.mu.Unlock()
	if !need {
		return
	}
	t := m.opt.Bridge.Register(rq.Tools, s)
	m.mu.Lock()
	s.tenant = t
	m.mu.Unlock()
}

// prepare resumes a session that the runtime no longer holds open, after a
// restart or a park, and applies the model.
func (m *Manager) prepare(ctx context.Context, s *Session, rq *Request) error {
	m.mu.Lock()
	resume, parkDone := s.needsResume, s.parkDone
	m.mu.Unlock()
	if resume {
		// A close still on its way would close the resumed session.
		if parkDone != nil {
			select {
			case <-parkDone:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		conn, err := m.opt.Runtime.Conn()
		if err != nil {
			return err
		}
		if err := m.opt.Runtime.EnsureWorkDir(s.workDir); err != nil {
			return fmt.Errorf("work dir: %w", err)
		}
		if _, err := conn.ResumeSession(ctx, sdk.ResumeSessionRequest{
			SessionId: sdk.SessionId(s.id), Cwd: s.workDir, McpServers: m.mcpServers(s),
		}); err != nil {
			return fmt.Errorf("session/resume: %w", err)
		}
		m.log.Info("resumed session", logSession(s.id))
		m.mu.Lock()
		s.needsResume = false
		s.model = acp.Model{}
		m.mu.Unlock()
	}
	if s.model != rq.Model && !s.currentTurn().active() {
		if err := m.opt.Runtime.ApplyModel(ctx, s.id, rq.Model); err != nil {
			return err
		}
		s.model = rq.Model
	}
	return nil
}

// acquire finds the session for a request and marks it busy. It returns
// nil when a new session is needed; start is the first message the runtime
// has not seen. retry reports a request sent again after an empty reply.
// ids are the request's trailing tool result ids as the client sent them.
func (m *Manager) acquire(rq *Request, fps, ids []string) (s *Session, start int, retry bool, oerr *openai.Error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// 0. The same request again after a reply with no text and no tool calls.
	// Droid rejects such a reply and retries without it; the runtime already
	// holds that empty turn, so the session goes on instead of a replay.
	// Fingerprints leave out call ids, so the result ids tell a retry from
	// an identical chat submitting its own results for the first time.
	key := toolsKey(rq.Tools)
	empty := fingerprint(openai.Message{Role: "assistant"})
	for _, c := range m.sessions {
		if c.owner != rq.Owner || c.toolsKey != key || c.busy || len(c.history) != len(fps)+1 {
			continue
		}
		if c.history[len(fps)] == empty && slices.Equal(c.history[:len(fps)], fps) && slices.Equal(c.lastResults, ids) {
			c.busy = true
			return c, len(fps), true, nil
		}
	}

	// 1. Tool results for calls this gateway issued.
	lastAssistant := -1
	for i, msg := range rq.Messages {
		if msg.Role == "assistant" {
			lastAssistant = i
		}
	}
	for _, msg := range rq.Messages[lastAssistant+1:] {
		if msg.Role != "tool" {
			continue
		}
		// An interrupted session's results were consumed by the turn the
		// client cut short; the request is matched by its history below.
		owner := m.calls[msg.ToolCallID]
		if owner == nil || owner.owner != rq.Owner || owner.interrupted {
			continue
		}
		if s != nil && s != owner {
			return nil, 0, false, openai.InvalidRequest("messages", "tool results belong to different conversations")
		}
		s = owner
	}
	if s != nil {
		if s.busy {
			return nil, 0, false, openai.Busy("this conversation is already being served by another request")
		}
		s.busy = true
		return s, lastAssistant + 1, false, nil
	}

	// 2. Longest recorded prefix: the client re-sent what the runtime saw
	// and appended new user input.
	var best []*Session // the longest matches; more than one means identical chats
	n := 0              // how much of best's history the request re-sends
	for _, c := range m.sessions {
		h := c.history
		// Droid takes an empty reply when its retry gets one too, but leaves
		// it out of every later request.
		if k := len(h) - 1; k >= 0 && h[k] == empty && (k >= len(fps) || fps[k] != empty) {
			h = h[:k]
		}
		if c.owner != rq.Owner || c.toolsKey != key || c.busy || len(h) >= len(fps) {
			continue
		}
		if len(best) > 0 && len(h) < n {
			continue
		}
		if !slices.Equal(h, fps[:len(h)]) {
			continue
		}
		onlyInput := true
		for _, msg := range rq.Messages[len(h):] {
			if msg.Role != "user" && msg.Role != "tool" {
				onlyInput = false
			}
		}
		if !onlyInput {
			continue
		}
		if len(best) > 0 && len(h) > n {
			best = best[:0]
		}
		best, n = append(best, c), len(h)
	}
	if len(best) > 0 {
		var echoed []openai.ToolCall
		if n > 0 {
			echoed = rq.Messages[n-1].ToolCalls
		}
		s = pickTied(best, echoed)
	}
	if s != nil {
		s.busy = true
		rq.Messages = adoptCallIDs(rq.Messages, n-1, s.lastCalls)
		return s, n, false, nil
	}
	return nil, 0, false, nil
}

// pickTied chooses among sessions whose recorded history is identical. Calls
// the client echoes belong to the session that issued those ids. Ids of our own
// format that no candidate issued belong to a chat that is gone; adopting them
// would mix two conversations. Only a client that renamed the ids is matched
// by content, and only when a single candidate is left.
func pickTied(cands []*Session, echoed []openai.ToolCall) *Session {
	if len(echoed) == 0 {
		return cands[0]
	}
	for _, c := range cands {
		if slices.EqualFunc(c.lastCalls, echoed, func(id string, tc openai.ToolCall) bool { return id == tc.ID }) {
			return c
		}
	}
	if slices.ContainsFunc(echoed, func(tc openai.ToolCall) bool { return bridge.IsCallID(tc.ID) }) || len(cands) > 1 {
		return nil
	}
	return cands[0]
}

// adoptCallIDs gives the tool calls of the echoed assistant message at index
// at the ids the gateway issued for them, and rewrites the results that
// follow to match. The prefix match already showed that message is the
// session's last response (same calls, same order), so ids pair by position.
func adoptCallIDs(msgs []openai.Message, at int, issued []string) []openai.Message {
	if len(issued) == 0 {
		return msgs
	}
	ids := map[string]string{}
	for i, tc := range msgs[at].ToolCalls {
		if tc.ID != issued[i] {
			ids[tc.ID] = issued[i]
		}
	}
	if len(ids) == 0 {
		return msgs
	}
	out := slices.Clone(msgs)
	calls := slices.Clone(out[at].ToolCalls)
	for i := range calls {
		calls[i].ID = issued[i]
	}
	out[at].ToolCalls = calls
	for i := at + 1; i < len(out); i++ {
		if id, ok := ids[out[i].ToolCallID]; ok && out[i].Role == "tool" {
			out[i].ToolCallID = id
		}
	}
	return out
}

// resultIDs returns the ids of the tool results after the last assistant
// message.
func resultIDs(msgs []openai.Message) []string {
	var ids []string
	for _, msg := range slices.Backward(msgs) {
		if msg.Role == "assistant" {
			break
		}
		if msg.Role == "tool" {
			ids = append(ids, msg.ToolCallID)
		}
	}
	return ids
}

// release ends the request's hold on a session. A response (out) is
// recorded after the request's messages (fps, with result ids); nil out
// records nothing.
func (m *Manager) release(s *Session, fps, ids []string, out *Outcome) {
	if out != nil {
		fps = append(fps, fingerprint(assistantMessage(out)))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s.busy = false
	s.lastUsed = time.Now()
	if out != nil {
		s.history = fps
		s.lastResults = ids
		s.lastCalls = s.lastCalls[:0]
		for _, c := range out.ToolCalls {
			s.lastCalls = append(s.lastCalls, c.ID)
		}
		s.interrupted = false
	}
}

// interrupt ends a request whose client went away mid-reply. The session
// stays: the runtime keeps the whole conversation, so the next request goes
// on with full memory. The turn is canceled and, once it ends, the session
// records the request's messages without a reply, and that its last reply was
// cut short, so the results the turn consumed are not taken for new ones (see
// acquire). A turn that will not end leaves the session in an
// unknown state, so it is closed.
func (m *Manager) interrupt(s *Session, fps, ids []string) {
	if t := s.currentTurn(); t.active() {
		m.opt.Runtime.Cancel(context.WithoutCancel(m.ctx), s.id)
		select {
		case <-t.done:
		case <-time.After(turnEndWait):
			m.release(s, nil, nil, nil)
			m.close(s, "the client went away and the canceled turn did not end")
			return
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s.busy = false
	s.lastUsed = time.Now()
	s.history = fps
	s.lastResults = ids
	s.lastCalls = s.lastCalls[:0]
	s.interrupted = true
}

// MCPServerName returns the MCP server name registered for a runtime
// session, or "" if the session has none.
func (m *Manager) MCPServerName(sessionID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[sessionID]; s != nil {
		return s.mcpName
	}
	return ""
}

func (m *Manager) mcpServers(s *Session) []sdk.McpServer {
	m.mu.Lock()
	t := s.tenant
	m.mu.Unlock()
	if t == nil {
		return []sdk.McpServer{}
	}
	return []sdk.McpServer{{Http: &sdk.McpServerHttpInline{
		Type:    "http",
		Name:    s.mcpName,
		Url:     m.opt.BridgeURL() + "/mcp/" + t.ID,
		Headers: []sdk.HttpHeader{{Name: "Authorization", Value: "Bearer " + t.Secret}},
	}}}
}

// create starts a runtime session for the request and marks it busy.
func (m *Manager) create(ctx context.Context, rq *Request) (*Session, *openai.Error) {
	if err := m.makeRoom(); err != nil {
		return nil, err
	}
	conn, err := m.opt.Runtime.Conn()
	if err != nil {
		return nil, openai.Unavailable("%v", err)
	}
	dir, err := m.opt.Runtime.NewWorkDir()
	if err != nil {
		return nil, openai.Internal("cannot create a session directory")
	}
	s := &Session{
		m: m, owner: rq.Owner, toolsKey: toolsKey(rq.Tools), workDir: dir, q: newQueue(),
		busy: true, lastUsed: time.Now(),
		emitted: map[string]*bridge.Call{}, answered: map[string]bool{}, expired: map[string]*bridge.Call{},
	}
	if len(rq.Tools) > 0 {
		s.tenant = m.opt.Bridge.Register(rq.Tools, s)
		// The runtime shares MCP servers by name across its sessions, so each
		// session's server needs a name no other session has; a collision
		// would route one tenant's tool calls to another. A counter cannot
		// collide within this process.
		s.mcpName = fmt.Sprintf("%s-%d", m.opt.MCPServerName, m.mcpSeq.Add(1))
	}
	req := sdk.NewSessionRequest{Cwd: dir, McpServers: m.mcpServers(s)}
	if sys := systemText(rq.Messages); sys != "" {
		req.Meta = map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": sys}}}
	}
	resp, err := conn.NewSession(ctx, req)
	if err != nil {
		m.opt.Bridge.Remove(s.tenant)
		m.opt.Runtime.RemoveWorkDir(dir)
		return nil, upstreamError(err)
	}
	s.id = string(resp.SessionId)
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
	if err := m.opt.Runtime.ApplyModel(ctx, s.id, rq.Model); err != nil {
		m.close(s, "model selection failed")
		return nil, upstreamError(err)
	}
	s.model = rq.Model
	m.log.Info("session created", logSession(s.id), slog.Int("tools", len(rq.Tools)), slog.String("model", rq.Model.ID))
	return s, nil
}

// makeRoom parks the least recently used idle live session when the
// gateway is full of live sessions.
func (m *Manager) makeRoom() *openai.Error {
	m.mu.Lock()
	live := 0
	var victim *Session
	for _, s := range m.sessions {
		if s.parked {
			continue
		}
		live++
		if !s.busy && (victim == nil || s.lastUsed.Before(victim.lastUsed)) {
			victim = s
		}
	}
	if m.opt.MaxSessions <= 0 || live < m.opt.MaxSessions {
		m.mu.Unlock()
		return nil
	}
	if victim == nil {
		m.mu.Unlock()
		return openai.TooManySessions()
	}
	p := m.markParked(victim)
	m.mu.Unlock()
	m.finishPark(victim, p, "evicted (max sessions)")
	return nil
}

// retryNote is the prompt for a request sent again after an empty reply;
// the request itself holds nothing the runtime has not seen.
const retryNote = "The client did not accept your last reply because it had no text and no tool calls, and asked again. Reply to the latest input."

// serve delivers the new input to the runtime and streams the response.
func (m *Manager) serve(ctx context.Context, s *Session, rq *Request, start int, fresh, retry bool, em Emitter) (*Outcome, *Partial) {
	names := callNames(rq.Messages)
	input := rq.Messages[start:]
	if t := s.currentTurn(); t.active() {
		pending, err := s.resolve(input)
		if err != nil {
			return nil, &Partial{Err: err, keep: true}
		}
		if len(pending) == 0 {
			return m.consume(ctx, s, rq, em)
		}
		// Input other than results for the waiting calls cannot be added to
		// a running turn: cancel it and send everything as a new prompt.
		s.abandon("The user sent a new message, so this call was stopped. If the client has its result, it is in that message; do not run the tool again unless the user asks.")
		m.opt.Runtime.Cancel(ctx, s.id)
		select {
		case <-t.done:
		case <-ctx.Done():
			return nil, &Partial{Err: openai.Timeout("timed out canceling the previous turn")}
		}
	} else if err := s.checkLate(input); err != nil {
		return nil, &Partial{Err: err, keep: true}
	}

	blocks := promptBlocks(input, names)
	if retry {
		m.log.Info("the client retried an empty reply; continuing the session", logSession(s.id))
		blocks = append(blocks, sdk.TextBlock(retryNote))
	}
	// A capping runtime cuts a message at its end, where the new input is, so
	// the replay gets what the input leaves and the input is cut only when it
	// alone is too big. The room reserves the note that omits older messages.
	limit := m.opt.MaxPromptBytes
	var replay string
	if fresh && start > 0 {
		budget := m.opt.ReplayBudget
		if limit > 0 {
			wrapper := len(replayHead) + len(replayTail) + len(omittedNote(start)) + 1
			room := limit - textBytes(blocks) - wrapper
			if rq.JSONObject {
				room -= len(jsonInstruction)
			}
			budget = min(budget, room)
		}
		if text := transcript(rq.Messages[:start], budget); text != "" {
			replay = replayHead + text + replayTail
		}
	}
	if len(blocks) == 0 && replay == "" {
		return nil, &Partial{Err: openai.InvalidRequest("messages", "the request contains no new input for the model"), keep: true}
	}
	if rq.JSONObject {
		blocks = append(blocks, sdk.TextBlock(jsonInstruction))
	}
	blocks = spaced(blocks)
	if limit > 0 {
		blocks = fitText(blocks, limit-len(replay), limit)
	}
	if replay != "" {
		blocks = append([]sdk.ContentBlock{sdk.TextBlock(replay)}, blocks...)
	}
	s.markAnswered(input)
	s.startTurn(m.ctx, blocks)
	return m.consume(ctx, s, rq, em)
}

// consume relays turn events until the turn ends or tool calls are ready.
func (m *Manager) consume(ctx context.Context, s *Session, rq *Request, em Emitter) (*Outcome, *Partial) {
	out := &Outcome{}
	sent := false
	quota := ""
	fail := func(err *openai.Error) (*Outcome, *Partial) { return nil, &Partial{Err: err, Sent: sent} }
	left := func() (*Outcome, *Partial) {
		return nil, &Partial{Err: openai.Internal("the client went away"), Sent: sent, gone: true}
	}
	for {
		ev, ok := s.q.pop()
		if !ok {
			select {
			case <-s.q.wake:
				continue
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return fail(openai.Timeout("the request exceeded the gateway timeout"))
				}
				return left()
			}
		}
		var err error
		switch ev.kind {
		case evText:
			out.Content += ev.text
			sent = true
			err = em.Text(ev.text)
		case evThought:
			if rq.EmitThinks {
				out.Reasoning += ev.text
				sent = true
				err = em.Reasoning(ev.text)
			}
		case evToolCall:
			if ev.call.Settled() {
				continue
			}
			s.emit(ev.call)
			m.mu.Lock()
			m.calls[ev.call.ID] = s
			m.mu.Unlock()
			out.ToolCalls = append(out.ToolCalls, ev.call)
			sent = true
			if err = em.ToolCall(ev.call); err == nil {
				// Answer at once: the runtime issues MCP calls one at a time, so
				// waiting for more calls only delays this one.
				out.FinishReason = "tool_calls"
				out.Usage = s.callUsage()
				return out, nil
			}
		case evQuota:
			quota = ev.text
		case evDone:
			if ev.err != nil {
				return fail(upstreamError(ev.err))
			}
			if quota != "" {
				now := time.Now()
				at := quotaReset(quota, now)
				m.limitUntil(at)
				m.log.Warn("the account quota is exhausted", logSession(s.id), slog.Time("resets_at", at))
				return fail(openai.UsageLimit(at, now))
			}
			out.FinishReason = finishReason(ev.stop)
			out.Usage = s.turnUsage(ev.usage)
			return out, nil
		}
		if err != nil {
			// A write fails only when the client closed the connection, and the
			// context may not have ended yet.
			return left()
		}
	}
}

func (s *Session) startTurn(ctx context.Context, blocks []sdk.ContentBlock) {
	t := &turn{done: make(chan struct{})}
	s.q.reset()
	s.mu.Lock()
	s.cur = t
	s.context = nil
	s.mu.Unlock()
	conn, err := s.m.opt.Runtime.Conn()
	go func() {
		defer close(t.done)
		if err != nil {
			s.q.push(event{kind: evDone, err: err})
			return
		}
		resp, err := conn.Prompt(ctx, sdk.PromptRequest{SessionId: sdk.SessionId(s.id), Prompt: blocks})
		if err == nil {
			s.logTurnUsage(resp.StopReason, resp.Usage)
		}
		s.q.push(event{kind: evDone, stop: resp.StopReason, usage: resp.Usage, err: err})
	}()
}

func (s *Session) emit(c *bridge.Call) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitted[c.ID] = c
}

// resolve hands tool results to the calls waiting in the bridge. It returns
// the input that is not a result for a waiting call. Two kinds of user
// message after the results are not returned, because a running turn takes no
// new prompt: Droid's messages carrying the results' images join their
// results, and its notices (a background task ending, a system reminder) join
// the last result. Text the user typed is returned: the model must read it as a
// prompt, not as tool output.
func (s *Session) resolve(input []openai.Message) ([]openai.Message, *openai.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var results, rest []openai.Message
	lastResult := -1
	for i, msg := range input {
		if msg.Role == "tool" && s.answered[msg.ToolCallID] {
			return nil, openai.InvalidRequest("messages", "the result for tool call %q was already submitted", msg.ToolCallID)
		}
		if msg.Role == "tool" && s.emitted[msg.ToolCallID] != nil {
			results = append(results, msg)
			lastResult = i
			continue
		}
		rest = append(rest, msg)
	}
	var images []bridge.Image
	if n := len(results); n > 0 && n == lastResult+1 {
		found, after := toolImages(rest)
		note, isNote := noticeText(after)
		if len(after) == 0 || isNote {
			for _, imgs := range found {
				images = append(images, imgs...)
			}
			rest = nil
		}
		if isNote {
			last := &results[len(results)-1]
			last.Content = openai.TextContent(last.Content.Text() + "\n\n[message from the client]: " + note)
		}
	}
	if len(rest) > 0 {
		return rest, nil
	}
	// A response carries one call, so there is one result.
	for _, msg := range results {
		c := s.emitted[msg.ToolCallID]
		delete(s.emitted, c.ID)
		s.answered[c.ID] = true
		c.Resolve(bridge.Result{Content: msg.Content.Text(), Images: images})
	}
	return nil, nil
}

// toolImageMarker opens the user message Droid's Chat Completions serializer
// adds after the tool messages for each result that returned images.
const toolImageMarker = "Image content from tool result:"

// toolImages takes the leading run of Droid's tool image messages off msgs
// and returns their images, one slice per message, and the messages left.
func toolImages(msgs []openai.Message) (images [][]bridge.Image, rest []openai.Message) {
	for i, m := range msgs {
		imgs, ok := toolImageMessage(m)
		if !ok {
			return images, msgs[i:]
		}
		images = append(images, imgs)
	}
	return images, nil
}

// toolImageMessage reports whether m is a Droid tool image message: the
// marker text followed only by base64 data: images.
func toolImageMessage(m openai.Message) ([]bridge.Image, bool) {
	parts := m.Content.Parts
	if m.Role != "user" || len(parts) < 2 || parts[0].Type != "text" || parts[0].Text != toolImageMarker {
		return nil, false
	}
	imgs := make([]bridge.Image, 0, len(parts)-1)
	for _, p := range parts[1:] {
		if p.Type != "image_url" {
			return nil, false
		}
		mime, data, ok := parseDataURL(p.ImageURL.URL)
		if !ok {
			return nil, false
		}
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, false
		}
		imgs = append(imgs, bridge.Image{MIMEType: mime, Data: raw})
	}
	return imgs, true
}

// noticeText joins the text of messages that are all text-only client
// notices.
func noticeText(msgs []openai.Message) (string, bool) {
	var parts []string
	for _, m := range msgs {
		if m.Role != "user" || !m.Notice {
			return "", false
		}
		for _, p := range m.Content.Parts {
			if p.Type != "text" {
				return "", false
			}
		}
		if t := strings.TrimSpace(m.Content.Text()); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n\n"), len(parts) > 0
}

// abandon settles waiting calls when their turn is being canceled.
func (s *Session) abandon(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, c := range s.emitted {
		delete(s.emitted, id)
		s.expired[id] = c
		c.Resolve(bridge.Result{Content: reason, IsError: true})
	}
}

// checkLate rejects results already consumed. Results for calls whose turn
// ended are sent as ordinary input of a new turn.
func (s *Session) checkLate(input []openai.Message) *openai.Error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, msg := range input {
		if msg.Role == "tool" && s.answered[msg.ToolCallID] {
			return openai.InvalidRequest("messages", "the result for tool call %q was already submitted", msg.ToolCallID)
		}
	}
	return nil
}

func (s *Session) markAnswered(input []openai.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, msg := range input {
		if msg.Role == "tool" {
			s.answered[msg.ToolCallID] = true
			delete(s.emitted, msg.ToolCallID)
			delete(s.expired, msg.ToolCallID)
		}
	}
}

func assistantMessage(out *Outcome) openai.Message {
	msg := openai.Message{Role: "assistant"}
	if out.Content != "" {
		msg.Content = openai.TextContent(out.Content)
	}
	for _, c := range out.ToolCalls {
		msg.ToolCalls = append(msg.ToolCalls, openai.ToolCall{ID: c.ID, Type: "function", Function: openai.FunctionCall{Name: c.Name, Arguments: c.Args}})
	}
	return msg
}

func finishReason(stop sdk.StopReason) string {
	switch stop {
	case sdk.StopReasonMaxTokens, sdk.StopReasonMaxTurnRequests:
		return "length"
	case sdk.StopReasonRefusal:
		return "content_filter"
	default:
		return "stop"
	}
}

// callUsage is the usage of a response that hands out a tool call while the
// turn goes on. The runtime reports a turn's output only when the turn ends,
// so the completion is 0. It returns nil before the first usage_update.
func (s *Session) callUsage() *openai.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.context == nil {
		return nil
	}
	return &openai.Usage{PromptTokens: *s.context, TotalTokens: *s.context}
}

// turnUsage is the usage of the response that ends a turn. The runtime's
// prompt-end counts are sums over every model call of the turn, so they
// describe the cost but not the context: the prompt tokens come from the
// latest usage_update, and only without one from the summed input. Output
// already includes the thought tokens. Counts are never estimated: it
// returns nil when the runtime reported none.
func (s *Session) turnUsage(u *sdk.Usage) *openai.Usage {
	if u == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prompt := u.InputTokens
	if u.CachedReadTokens != nil {
		prompt += *u.CachedReadTokens
	}
	if s.context != nil {
		prompt = *s.context
	}
	res := &openai.Usage{PromptTokens: prompt, CompletionTokens: u.OutputTokens, TotalTokens: prompt + u.OutputTokens}
	if u.ThoughtTokens != nil {
		res.CompletionTokensDetails = &openai.CompletionTokensDetails{ReasoningTokens: *u.ThoughtTokens}
	}
	return res
}

// logTurnUsage logs the runtime's own counts for a turn, which the response's
// usage cannot carry, for every turn the runtime ends, canceled ones
// included. input_tokens excludes the cached reads, so cached/(input+cached)
// is how much of the turn's prompts the cache served. Both are sums over
// every model call of the turn. context is the size after the latest model
// call, when the runtime reported it.
func (s *Session) logTurnUsage(stop sdk.StopReason, u *sdk.Usage) {
	if u == nil {
		return
	}
	attrs := []any{
		logSession(s.id),
		slog.String("stop", string(stop)),
		slog.Int("input_tokens", u.InputTokens),
		slog.Int("cached_read_tokens", zeroIfNil(u.CachedReadTokens)),
		slog.Int("output_tokens", u.OutputTokens),
		slog.Int("thought_tokens", zeroIfNil(u.ThoughtTokens)),
	}
	s.mu.Lock()
	if s.context != nil {
		attrs = append(attrs, slog.Int("context", *s.context))
	}
	s.mu.Unlock()
	s.m.log.Info("turn usage", attrs...)
}

func zeroIfNil(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

func upstreamError(err error) *openai.Error {
	if errors.Is(err, acp.ErrNotReady) {
		return openai.Unavailable("%v", err)
	}
	msg := err.Error()
	if re, ok := errors.AsType[*sdk.RequestError](err); ok {
		msg = re.Message
		// The detail (for example RESOURCE_EXHAUSTED) is often only in data.
		if re.Data != nil {
			if d, jerr := json.Marshal(re.Data); jerr == nil {
				msg += ": " + string(d)
			}
		}
	}
	low := strings.ToLower(msg)
	if strings.Contains(low, "resource_exhausted") || strings.Contains(low, "quota") || strings.Contains(low, "rate limit") || strings.Contains(low, "429") {
		return openai.RateLimited("the runtime reported a rate limit: %s", msg)
	}
	if strings.Contains(low, "connection closed") || strings.Contains(low, "peer disconnected") {
		return openai.Unavailable("the runtime connection was lost")
	}
	return openai.Upstream("the runtime turn failed: %s", msg)
}

func logSession(id string) slog.Attr { return slog.String("session", id) }
func logCall(id string) slog.Attr    { return slog.String("call_id", id) }
func logReason(r string) slog.Attr   { return slog.String("reason", r) }
func logTitle(t string) slog.Attr    { return slog.String("title", t) }
