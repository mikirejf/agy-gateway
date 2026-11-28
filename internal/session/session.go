package session

import (
	"sync"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acp"
	"github.com/sujoshua/agy-gateway/internal/bridge"
)

type eventKind int

const (
	evText eventKind = iota
	evThought
	evToolCall
	evQuota // the runtime's report of an exhausted quota
	evDone
)

// event is one thing that happened during a runtime turn.
type event struct {
	kind  eventKind
	text  string
	call  *bridge.Call
	stop  sdk.StopReason
	usage *sdk.Usage
	err   error
}

// queue is an unbounded FIFO of turn events. Producers never block, so a
// slow or absent HTTP reader cannot stall the ACP connection.
type queue struct {
	mu    sync.Mutex
	items []event
	wake  chan struct{}
}

func newQueue() *queue { return &queue{wake: make(chan struct{}, 1)} }

func (q *queue) push(e event) {
	q.mu.Lock()
	q.items = append(q.items, e)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *queue) pop() (event, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return event{}, false
	}
	e := q.items[0]
	q.items[0] = event{}
	q.items = q.items[1:]
	return e, true
}

func (q *queue) reset() {
	q.mu.Lock()
	q.items = nil
	q.mu.Unlock()
}

// turn is one session/prompt call; done closes after its Done event.
type turn struct{ done chan struct{} }

func (t *turn) active() bool {
	if t == nil {
		return false
	}
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

// Session is one runtime conversation bound to one OpenAI conversation.
type Session struct {
	m        *Manager
	id       string // ACP session id
	owner    string
	toolsKey string
	workDir  string
	mcpName  string // name of the tenant's MCP server, "" without tools
	q        *queue

	// Fields below are guarded by m.mu.
	busy        bool
	closed      bool
	needsResume bool
	// tenant is the bridge server of the session's tools. It is nil without
	// tools, and for a session restored after a gateway restart until a
	// request that matches it brings the tools.
	tenant *bridge.Tenant
	// parked sessions are closed in the runtime but keep their files, work
	// dir and tenant; they match requests like live ones, and a request
	// resumes them. They do not count toward MaxSessions.
	parked      bool
	parkDone    chan struct{} // closes when the runtime has been told to close a session being parked
	lastUsed    time.Time
	history     []string // message fingerprints the runtime has seen
	lastCalls   []string // ids of the tool calls in the last response, in order
	lastResults []string // client's ids of the tool results in the last request
	interrupted bool     // the client left mid-reply; see acquire. Lasts until a turn ends.
	model       acp.Model

	mu sync.Mutex
	// Fields below are guarded by mu.
	cur      *turn
	context  *int                    // tokens in context after the latest model call of the turn; nil until reported
	emitted  map[string]*bridge.Call // calls returned to the client, awaiting results
	answered map[string]bool         // call ids whose results were consumed
	expired  map[string]*bridge.Call // calls that settled without a client result
}

func (s *Session) currentTurn() *turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// ToolCall implements bridge.Sink.
func (s *Session) ToolCall(c *bridge.Call) { s.q.push(event{kind: evToolCall, call: c}) }

// CallExpired implements bridge.Sink.
func (s *Session) CallExpired(c *bridge.Call, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answered[c.ID] {
		return
	}
	delete(s.emitted, c.ID)
	s.expired[c.ID] = c
	s.m.log.Info("tool call settled without a client result", logSession(s.id), logCall(c.ID), logReason(reason))
}

func (s *Session) onUpdate(n sdk.SessionNotification) {
	u := n.Update
	switch {
	case u.AgentMessageChunk != nil:
		if t := u.AgentMessageChunk.Content.Text; t != nil && t.Text != "" {
			kind := evText
			if isQuotaMessage(t.Text) {
				kind = evQuota
			}
			s.q.push(event{kind: kind, text: t.Text})
		}
	case u.AgentThoughtChunk != nil:
		if t := u.AgentThoughtChunk.Content.Text; t != nil && t.Text != "" {
			s.q.push(event{kind: evThought, text: t.Text})
		}
	case u.UsageUpdate != nil:
		// The runtime sends one after each model call, before it emits that
		// call's tool call.
		used := u.UsageUpdate.Used
		s.mu.Lock()
		s.context = &used
		s.mu.Unlock()
	case u.ToolCall != nil:
		// Calls into the bridge surface through MCP; the ACP notification is
		// only bookkeeping and is hidden from the client.
		if !acp.IsOwnMCPCall(u.ToolCall.Meta, u.ToolCall.Kind, u.ToolCall.Title, s.mcpName) {
			s.m.log.Debug("runtime tool call (not exposed)", logSession(s.id), logTitle(u.ToolCall.Title))
		}
	default:
	}
}
