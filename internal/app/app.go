// Package app wires the runtime supervisor, tool bridge, session manager
// and HTTP server into one gateway.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/sujoshua/agy-gateway/internal/acp"
	"github.com/sujoshua/agy-gateway/internal/bridge"
	"github.com/sujoshua/agy-gateway/internal/config"
	"github.com/sujoshua/agy-gateway/internal/harness"
	"github.com/sujoshua/agy-gateway/internal/install"
	"github.com/sujoshua/agy-gateway/internal/server"
	"github.com/sujoshua/agy-gateway/internal/session"
)

// App is a gateway instance.
type App struct {
	Runtime  *acp.Runtime
	Sessions *session.Manager
	Bridge   *bridge.Bridge

	cfg *config.Config
	log *slog.Logger
	srv *server.Server
	// harness says which localharness the runtime uses: "official",
	// "custom", "patched", or "patch failed" (the official one is used).
	harness atomic.Value

	bridgeLn  net.Listener
	bridgeURL string
}

// New builds a gateway. start launches the runtime; nil runs cfg.RuntimeCmd.
// The manager's turns run on ctx.
func New(ctx context.Context, cfg *config.Config, log *slog.Logger, version string, start acp.Starter) (*App, error) {
	if err := os.MkdirAll(cfg.WorkDir, 0o700); err != nil {
		return nil, fmt.Errorf("work dir: %w", err)
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", cfg.BridgeListen)
	if err != nil {
		return nil, fmt.Errorf("bridge listener: %w", err)
	}
	a := &App{cfg: cfg, log: log, bridgeLn: ln, bridgeURL: "http://" + ln.Addr().String()}
	a.harness.Store("official")
	if start == nil {
		start = a.starter()
	}
	a.Bridge = bridge.New(bridge.Options{
		ResultTimeout: cfg.ToolResultTimeout,
		SchemaBudget:  cfg.SchemaBudget,
		Logger:        log.With(slog.String("component", "bridge")),
	})
	a.Runtime = acp.New(acp.Options{
		Start:        start,
		WorkDir:      cfg.WorkDir,
		GeminiDir:    GeminiDir(cfg),
		MCPServerFor: func(id string) string { return a.Sessions.MCPServerName(id) },
		Version:      version,
		Logger:       log.With(slog.String("component", "acp")),
		OnUpdate:     func(n sdk.SessionNotification) { a.Sessions.Dispatch(n) },
		OnRestart:    func(err error) { a.Sessions.RuntimeRestarted(err) },
	})
	a.Sessions = session.NewManager(ctx, session.Options{
		Runtime:        a.Runtime,
		Bridge:         a.Bridge,
		BridgeURL:      func() string { return a.bridgeURL },
		MCPServerName:  cfg.MCPServerName,
		TTL:            cfg.SessionTTL,
		Retention:      cfg.SessionRetention,
		SweepInterval:  min(time.Minute, cfg.SessionTTL/2),
		MaxSessions:    cfg.MaxSessions,
		ReplayBudget:   cfg.ReplayBudget,
		MaxPromptBytes: promptCap(cfg),
		IndexPath:      IndexPath(cfg),
		Logger:         log.With(slog.String("component", "session")),
	})
	a.srv = server.New(server.Options{
		APIKeys:           cfg.APIKeys,
		RequestTimeout:    cfg.RequestTimeout,
		IgnoreUnsupported: cfg.IgnoreUnsupported,
		EmitReasoning:     cfg.EmitReasoning,
		Harness:           a.harnessStatus,
		Logger:            log.With(slog.String("component", "http")),
	}, a.Runtime, a.Sessions)
	return a, nil
}

// promptCap is the cap on the text of one prompt: the official harness cuts
// a user message, the patched one does not.
func promptCap(cfg *config.Config) int {
	if len(cfg.HarnessPatchCmd) > 0 {
		return 0
	}
	return session.OfficialPromptCap
}

// starter runs the configured runtime. The first start downloads the
// runtime and patches the harness when configured; that happens inside the
// supervisor, so the HTTP server answers health checks meanwhile. A failed
// download is retried on the next start.
func (a *App) starter() acp.Starter {
	var (
		mu    sync.Mutex
		start acp.Starter
	)
	return func(ctx context.Context) (*acp.Process, error) {
		mu.Lock()
		defer mu.Unlock()
		if start == nil {
			cmd, err := RuntimeCmd(ctx, a.cfg, a.log)
			if err != nil {
				return nil, err
			}
			var env []string
			if path := a.prepareHarness(ctx, cmd); path != "" {
				env = append(env, harness.EnvVar+"="+path)
			}
			start = acp.ExecStarter(acp.ExecOptions{
				Cmd: cmd, Args: a.cfg.RuntimeArgs, Home: a.cfg.RuntimeHome, Dir: a.cfg.WorkDir, Env: env,
				Logger: a.log.With(slog.String("component", "runtime")),
			})
		}
		return start(ctx)
	}
}

func (a *App) harnessStatus() string {
	s, _ := a.harness.Load().(string)
	return s
}

// RuntimeCmd returns the runtime executable: cfg.RuntimeCmd if it exists,
// otherwise, with RuntimeDownload, the official runtime downloaded into
// cfg.RuntimeDir.
func RuntimeCmd(ctx context.Context, cfg *config.Config, log *slog.Logger) (string, error) {
	if _, err := exec.LookPath(cfg.RuntimeCmd); err == nil || !cfg.RuntimeDownload {
		return cfg.RuntimeCmd, nil
	}
	cmd, err := install.Ensure(ctx, install.Options{
		Version: cfg.RuntimeVersion, SHA256: cfg.RuntimeSHA256, Dir: cfg.RuntimeDir,
		KeepOld: cfg.RuntimeKeepOld,
		Logger:  log.With(slog.String("component", "install")),
	})
	if err != nil {
		return "", fmt.Errorf("runtime download: %w", err)
	}
	return cmd, nil
}

// prepareHarness returns the harness path to hand to the runtime at cmd,
// or "" to let it use the one next to itself. A failed patch is logged and
// falls back to the unpatched harness so the gateway still serves.
func (a *App) prepareHarness(ctx context.Context, cmd string) string {
	cfg := a.cfg
	if len(cfg.HarnessPatchCmd) == 0 {
		if cfg.HarnessPath != "" {
			a.harness.Store("custom")
		}
		return cfg.HarnessPath
	}
	log := a.log.With(slog.String("component", "harness"))
	path, err := harness.Prepare(ctx, harness.Options{
		Source: cfg.HarnessPath, RuntimeCmd: cmd, PatchCmd: cfg.HarnessPatchCmd,
		CacheDir: cfg.HarnessCacheDir, Logger: log,
	})
	if err != nil {
		a.harness.Store("patch failed")
		log.Error("harness patch failed; using the unpatched harness", slog.Any("err", err))
		return cfg.HarnessPath
	}
	a.harness.Store("patched")
	log.Info("using patched harness", slog.String("path", path))
	return path
}

// runtimeHome is the runtime's HOME: cfg.RuntimeHome, else the user's.
func runtimeHome(cfg *config.Config) string {
	if cfg.RuntimeHome != "" {
		return cfg.RuntimeHome
	}
	home, _ := os.UserHomeDir()
	return home
}

// GeminiDir is the runtime's ~/.gemini directory for cfg.
func GeminiDir(cfg *config.Config) string {
	home := runtimeHome(cfg)
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini")
}

// IndexPath is the file in which the gateway keeps its sessions across a
// restart, next to the runtime state it refers to. Empty when there is no
// home.
func IndexPath(cfg *config.Config) string {
	home := runtimeHome(cfg)
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "agy-gateway", "sessions.json")
}

// Handler is the public OpenAI-compatible API.
func (a *App) Handler() http.Handler { return a.srv.Handler() }

// BridgeURL is the loopback URL of the MCP tool bridge.
func (a *App) BridgeURL() string { return a.bridgeURL }

// Run runs the runtime, the session sweeper and the bridge until ctx ends,
// then closes all sessions and stops the runtime.
func (a *App) Run(ctx context.Context) error {
	runtimeDone := make(chan struct{})
	go func() { defer close(runtimeDone); a.Runtime.Run(ctx) }()
	mgrDone := make(chan struct{})
	go func() { defer close(mgrDone); a.Sessions.Run(ctx) }()
	bridgeSrv := &http.Server{Handler: a.Bridge, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- bridgeSrv.Serve(a.bridgeLn) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	<-mgrDone
	// The tool calls still waiting were settled when the manager stopped, so
	// what keeps a connection busy now is a runtime that is going away.
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if bridgeSrv.Shutdown(shutdown) != nil {
		_ = bridgeSrv.Close()
	}
	<-runtimeDone
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
