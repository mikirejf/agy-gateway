package acp

import (
	"context"
	"log/slog"
	"strings"

	sdk "github.com/coder/acp-go-sdk"
)

// client is the ACP client side the runtime calls back into. The gateway
// advertises no file system or terminal capability, so the runtime's own
// side-effect tools have nothing to act on through it.
type client struct{ r *Runtime }

var _ sdk.Client = (*client)(nil)

func (c *client) SessionUpdate(_ context.Context, n sdk.SessionNotification) error {
	if c.r.opt.OnUpdate != nil {
		c.r.opt.OnUpdate(n)
	}
	return nil
}

// RequestPermission approves only MCP calls into the gateway's own tool
// bridge and rejects every other tool the runtime wants to run.
func (c *client) RequestPermission(_ context.Context, p sdk.RequestPermissionRequest) (sdk.RequestPermissionResponse, error) {
	title := ""
	if p.ToolCall.Title != nil {
		title = *p.ToolCall.Title
	}
	kind := sdk.ToolKind("")
	if p.ToolCall.Kind != nil {
		kind = *p.ToolCall.Kind
	}
	server := ""
	if c.r.opt.MCPServerFor != nil {
		server = c.r.opt.MCPServerFor(string(p.SessionId))
	}
	allowed := isOwnMCPCall(p.ToolCall.Meta, kind, title, server)
	want := sdk.PermissionOptionKindRejectOnce
	if allowed {
		want = sdk.PermissionOptionKindAllowOnce
	}
	for _, o := range p.Options {
		if o.Kind == want {
			return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeSelected(o.OptionId)}, nil
		}
	}
	if !allowed {
		c.r.log.Info("rejected runtime tool", slog.String("session", string(p.SessionId)), slog.String("tool", title))
	}
	return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}, nil
}

// IsOwnMCPCall reports whether a runtime tool call goes to server, the MCP
// server the gateway registered for the call's session. Exported for the
// session layer, which hides these internal calls.
func IsOwnMCPCall(meta map[string]any, kind sdk.ToolKind, title, server string) bool {
	return isOwnMCPCall(meta, kind, title, server)
}

func isOwnMCPCall(meta map[string]any, kind sdk.ToolKind, title, server string) bool {
	if server == "" {
		return false
	}
	if isMCP, _ := meta["is_mcp_tool_call"].(bool); isMCP {
		name, _ := dig(meta, "mcp", "server").(string)
		return name == server
	}
	// agy 1.5.x sends no _meta on tool calls; an MCP call is kind "other"
	// titled "Run mcp_<server>_<tool>". agy shares MCP servers across the
	// sessions of one process, so only the session's own server name counts.
	// The whole title must match, so a shell command whose title is its own
	// text cannot pass for a bridge call.
	if kind != sdk.ToolKindOther {
		return false
	}
	rest, ok := strings.CutPrefix(title, "Run mcp_"+server+"_")
	return ok && isToolName(rest)
}

// isToolName matches OpenAI function names, the only names the bridge serves.
func isToolName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (*client) ReadTextFile(context.Context, sdk.ReadTextFileRequest) (sdk.ReadTextFileResponse, error) {
	return sdk.ReadTextFileResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodFsReadTextFile)
}

func (*client) WriteTextFile(context.Context, sdk.WriteTextFileRequest) (sdk.WriteTextFileResponse, error) {
	return sdk.WriteTextFileResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodFsWriteTextFile)
}

func (*client) CreateTerminal(context.Context, sdk.CreateTerminalRequest) (sdk.CreateTerminalResponse, error) {
	return sdk.CreateTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalCreate)
}

func (*client) KillTerminal(context.Context, sdk.KillTerminalRequest) (sdk.KillTerminalResponse, error) {
	return sdk.KillTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalKill)
}

func (*client) TerminalOutput(context.Context, sdk.TerminalOutputRequest) (sdk.TerminalOutputResponse, error) {
	return sdk.TerminalOutputResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalOutput)
}

func (*client) ReleaseTerminal(context.Context, sdk.ReleaseTerminalRequest) (sdk.ReleaseTerminalResponse, error) {
	return sdk.ReleaseTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalRelease)
}

func (*client) WaitForTerminalExit(context.Context, sdk.WaitForTerminalExitRequest) (sdk.WaitForTerminalExitResponse, error) {
	return sdk.WaitForTerminalExitResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalWaitForExit)
}
