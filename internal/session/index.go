package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sujoshua/agy-gateway/internal/bridge"
)

// indexVersion is the format of the session index, including how message
// fingerprints are computed (fingerprint in render.go). Bump it whenever
// either changes: an index of another version is not trusted, and its
// sessions are purged.
const indexVersion = 1

// index is what a gateway leaves behind for the next one: the sessions whose
// runtime state is kept, so their conversations can be resumed.
type index struct {
	Version  int          `json:"version"`
	Sessions []indexEntry `json:"sessions"`
}

type indexEntry struct {
	ID          string    `json:"id"`
	Owner       string    `json:"owner"`
	ToolsKey    string    `json:"toolsKey"`
	WorkDir     string    `json:"workDir"`
	MCPName     string    `json:"mcpName"`
	History     []string  `json:"history"`
	LastCalls   []string  `json:"lastCalls"`
	LastResults []string  `json:"lastResults"`
	Interrupted bool      `json:"interrupted,omitempty"`
	LastUsed    time.Time `json:"lastUsed"`
}

// writeIndex stores sessions in the index file: a temporary file in the same
// directory, renamed over the old one, so a reader never sees half of it.
func (m *Manager) writeIndex(sessions []*Session) error {
	m.mu.Lock()
	idx := index{Version: indexVersion, Sessions: make([]indexEntry, 0, len(sessions))}
	for _, s := range sessions {
		idx.Sessions = append(idx.Sessions, indexEntry{
			ID: s.id, Owner: s.owner, ToolsKey: s.toolsKey, WorkDir: s.workDir, MCPName: s.mcpName,
			History: slices.Clone(s.history), LastCalls: slices.Clone(s.lastCalls), LastResults: slices.Clone(s.lastResults),
			Interrupted: s.interrupted, LastUsed: s.lastUsed,
		})
	}
	m.mu.Unlock()
	slices.SortFunc(idx.Sessions, func(a, b indexEntry) int { return strings.Compare(a.ID, b.ID) })
	data, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	path := m.opt.IndexPath
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // fails once renamed, which is fine
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// restore loads the sessions a previous gateway left in the index file and
// deletes the file at once, so a crash later never reloads a stale one: its
// histories would no longer match what the runtime has. Sessions come back
// parked, to be resumed by the first request that matches them. It runs
// before the manager serves.
func (m *Manager) restore() {
	path := m.opt.IndexPath
	if path == "" {
		return
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: the path is operator configuration, not request input.
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		m.log.Error("cannot read the session index; ignoring it", slog.String("path", path), slog.Any("err", err))
		return
	}
	if err := os.Remove(path); err != nil {
		// A file that stays could be loaded again after the sessions moved on.
		m.log.Error("cannot delete the session index; purging the sessions it lists", slog.String("path", path), slog.Any("err", err))
		m.purgeListed(data)
		return
	}
	var head struct {
		Version int `json:"version"`
	}
	var idx index
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	switch err := json.Unmarshal(data, &head); {
	case err != nil:
		m.log.Error("the session index is not valid JSON; ignoring it", slog.Any("err", err))
		m.purgeListed(data)
		return
	case head.Version != indexVersion:
		m.log.Warn("the session index has another version; purging the sessions it lists", slog.Int("version", head.Version), slog.Int("want", indexVersion))
		m.purgeListed(data)
		return
	}
	if err := dec.Decode(&idx); err != nil {
		m.log.Error("the session index is malformed; purging the sessions it lists", slog.Any("err", err))
		m.purgeListed(data)
		return
	}

	cutoff := time.Now().Add(-m.opt.Retention)
	var maxSeq uint64
	restored := 0
	m.mu.Lock()
	for _, e := range idx.Sessions {
		if e.ID == "" || m.sessions[e.ID] != nil {
			continue
		}
		if e.LastUsed.Before(cutoff) {
			m.purgeEntry(e.ID, e.WorkDir)
			continue
		}
		s := &Session{
			m: m, id: e.ID, owner: e.Owner, toolsKey: e.ToolsKey, workDir: e.WorkDir, mcpName: e.MCPName, q: newQueue(),
			needsResume: true, parked: true, lastUsed: e.LastUsed,
			history: e.History, lastCalls: e.LastCalls, lastResults: e.LastResults, interrupted: e.Interrupted,
			emitted: map[string]*bridge.Call{}, answered: map[string]bool{}, expired: map[string]*bridge.Call{},
		}
		m.sessions[s.id] = s
		for _, id := range s.lastCalls {
			m.calls[id] = s
		}
		maxSeq = max(maxSeq, mcpNumber(s.mcpName))
		restored++
	}
	m.mu.Unlock()
	// Names stay unique within the runtime process, whose servers are shared by name.
	m.mcpSeq.Store(maxSeq)
	m.log.Info("restored sessions from the previous run", slog.Int("restored", restored), slog.Int("listed", len(idx.Sessions)))
}

// mcpNumber returns n of an MCP server name "<name>-<n>", or 0.
func mcpNumber(name string) uint64 {
	_, num, ok := strings.CutLast(name, "-")
	if !ok {
		return 0
	}
	n, err := strconv.ParseUint(num, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// purgeListed deletes the runtime state of the sessions an untrusted index
// lists, as far as their ids can be read.
func (m *Manager) purgeListed(data []byte) {
	var idx struct {
		Sessions []struct {
			ID      string `json:"id"`
			WorkDir string `json:"workDir"`
		} `json:"sessions"`
	}
	if json.Unmarshal(data, &idx) != nil {
		return
	}
	for _, e := range idx.Sessions {
		m.purgeEntry(e.ID, e.WorkDir)
	}
}

func (m *Manager) purgeEntry(id, workDir string) {
	m.log.Info("purging a session left by the previous run", logSession(id))
	m.opt.Runtime.PurgeSession(id)
	m.opt.Runtime.RemoveWorkDir(workDir)
}

// shutdown ends the manager's life without ending its sessions' state: it
// cancels running turns and writes the index, so the next gateway can resume
// the sessions. The runtime stops right after; it is not told to close them.
// A session that cannot be resumed reliably is purged: one serving a request
// has not recorded what the runtime already holds, and without an index
// nothing could resume any of them.
func (m *Manager) shutdown() {
	m.mu.Lock()
	var keep, drop []*Session
	for _, s := range m.sessions {
		if s.busy || m.opt.IndexPath == "" {
			drop = append(drop, s)
		} else {
			keep = append(keep, s)
		}
	}
	m.mu.Unlock()

	ctx := context.WithoutCancel(m.ctx)
	for _, s := range keep {
		if s.currentTurn().active() {
			m.opt.Runtime.Cancel(ctx, s.id)
		}
		// Settles the calls waiting in the bridge, which a stopping bridge
		// would otherwise wait for. The next gateway registers a new tenant.
		m.mu.Lock()
		t := s.tenant
		m.mu.Unlock()
		m.opt.Bridge.Remove(t)
	}
	if m.opt.IndexPath != "" {
		if err := m.writeIndex(keep); err != nil {
			m.log.Error("cannot write the session index; purging the sessions", slog.String("path", m.opt.IndexPath), slog.Any("err", err))
			drop = append(drop, keep...)
		} else {
			m.log.Info("saved sessions for the next run", slog.Int("sessions", len(keep)))
		}
	}
	for _, s := range drop {
		m.close(s, "shutdown")
	}
}
