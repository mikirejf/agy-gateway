package acp

import (
	"testing"

	sdk "github.com/coder/acp-go-sdk"
)

func TestIsOwnMCPCall(t *testing.T) {
	const own = "client-5534537c"
	other := sdk.ToolKindOther
	cases := []struct {
		name  string
		meta  map[string]any
		kind  sdk.ToolKind
		title string
		want  bool
	}{
		{"meta names the session's server", map[string]any{"is_mcp_tool_call": true, "mcp": map[string]any{"server": own}}, "", "", true},
		{"meta names another session's server", map[string]any{"is_mcp_tool_call": true, "mcp": map[string]any{"server": "client-9ac8897d"}}, other, "Run mcp_" + own + "_Script", false},
		// agy 1.5.18 sends no _meta; MCP calls are kind "other" titled "Run mcp_<server>_<tool>".
		{"agy title", nil, other, "Run mcp_" + own + "_get_marker", true},
		{"agy title from another session's server", nil, other, "Run mcp_client-9ac8897d_Script", false},
		{"agy title with the base name only", nil, other, "Run mcp_client_Script", false},
		{"agy title with a runtime-added suffix", nil, other, "Run mcp_" + own + "_d5969c56_Script", true},
		{"right title, shell kind", nil, sdk.ToolKindExecute, "Run mcp_" + own + "_Script", false},
		{"right title, read kind", nil, sdk.ToolKindRead, "Run mcp_" + own + "_Script", false},
		{"shell command posing as a bridge call", nil, other, "Run mcp_" + own + "_x; rm -rf /", false},
		{"no tool name", nil, other, "Run mcp_" + own + "_", false},
		{"built-in file read", nil, sdk.ToolKindRead, "File ../SKILL.md", false},
	}
	for _, c := range cases {
		if got := IsOwnMCPCall(c.meta, c.kind, c.title, own); got != c.want {
			t.Errorf("%s: IsOwnMCPCall(%v, %q, %q) = %v, want %v", c.name, c.meta, c.kind, c.title, got, c.want)
		}
	}
	if IsOwnMCPCall(nil, other, "Run mcp__Script", "") {
		t.Error("a session without a server approved a call")
	}
}
