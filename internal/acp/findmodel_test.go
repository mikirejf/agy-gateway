package acp

import "testing"

func TestFindModelPicksThinkingLevel(t *testing.T) {
	r := New(Options{})
	r.models = []Model{
		{ID: "neon", Value: "n"},
		{ID: "neon-low", Value: "n", ThinkingLevel: "low"},
		{ID: "neon-high", Value: "n", ThinkingLevel: "high"},
		{ID: "neon-xhigh", Value: "n", ThinkingLevel: "xhigh"},
		{ID: "flash", Value: "f"},
	}
	for _, c := range []struct{ id, effort, want string }{
		{"neon", "", "neon"},
		{"neon", "xhigh", "neon-xhigh"},
		{"neon", "low", "neon-low"},
		{"neon", "medium", "neon"}, // no such level: the runtime's default
		{"neon-low", "high", "neon-low"},
		{"flash", "xhigh", "flash"},
	} {
		if m, ok := r.FindModel(c.id, c.effort); !ok || m.ID != c.want {
			t.Errorf("FindModel(%q, %q) = %q, %v; want %q", c.id, c.effort, m.ID, ok, c.want)
		}
	}
}
