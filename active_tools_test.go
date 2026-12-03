package agent

import (
	"context"
	"testing"
)

// Ports the pure-filter parts of
// packages/agent/tests/unit/call-model-active-tools.test.ts (upstream
// observes the outbound request's `tools`; here the filter's output is the
// list CallModel converts to API tools and registers for execution).
func TestFilterToolsByActiveNames(t *testing.T) {
	a, b := makeSetTool("a"), makeSetTool("b")
	webSearch := NewServerTool(ServerToolConfig{Name: "web_search", Config: webSearchServerTool()})
	background := MustNewTool(ToolConfig[emptyInput]{
		Name:    "background",
		Execute: func(context.Context, emptyInput, ToolExecuteContext) (any, error) { return nil, nil },
	})

	cases := []struct {
		name        string
		tools       []Tool
		activeTools []string
		want        []string // nil => expect nil result
	}{
		{"sends only active tools", []Tool{a, b}, []string{"a"}, []string{"a"}},
		{"silently ignores unknown names", []Tool{a, b}, []string{"a", "missing"}, []string{"a"}},
		{"nil activeTools sends all tools", []Tool{a, b}, nil, []string{"a", "b"}},
		{"preserves tool order, not activeTools order", []Tool{a, b}, []string{"b", "a"}, []string{"a", "b"}},
		{"duplicate active names are harmless", []Tool{a, b}, []string{"b", "b"}, []string{"b"}},
		{"filtered-out tool is dropped (background/task case)", []Tool{background, a}, []string{"a"}, []string{"a"}},
		{"explicitly empty tools collapses to nil", []Tool{}, nil, nil},
		{"nil tools stays nil", nil, []string{"a"}, nil},
		{"filtering out every tool collapses to nil", []Tool{a, b}, []string{"missing"}, nil},
		{"empty non-nil activeTools drops every client tool", []Tool{a, b}, []string{}, nil},
		{"server tools always pass", []Tool{a, webSearch, b}, []string{"b"}, []string{"server:web_search_2025_08_26", "b"}},
		{"server tools pass even with empty activeTools", []Tool{a, webSearch}, []string{}, []string{"server:web_search_2025_08_26"}},
		{"server tool Name is not matched as a client name", []Tool{webSearch}, []string{"web_search"}, []string{"server:web_search_2025_08_26"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := filterToolsByActiveNames(tc.tools, tc.activeTools)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("got %v, want nil", toolIDs(got))
				}
				return
			}
			eq(t, "tools", toolIDs(got), tc.want)
		})
	}
}

func TestFilterToolsByActiveNamesDoesNotMutateInput(t *testing.T) {
	a, b := makeSetTool("a"), makeSetTool("b")
	in := []Tool{a, b}
	_ = filterToolsByActiveNames(in, []string{"b"})
	eq(t, "input", toolIDs(in), []string{"a", "b"})
}

// The documented pairing: a tool-set snapshot's CallModel fields fed back
// through the engine filter produce exactly the snapshot's active tools.
func TestFilterToolsByActiveNamesWithToolSetSnapshot(t *testing.T) {
	a, b, c := makeSetTool("a"), makeSetTool("b"), makeSetTool("c")
	webSearch := NewServerTool(ServerToolConfig{Config: webSearchServerTool()})
	ts := newSet(t, false, a, webSearch, b, c)
	ts = must(ts.Deactivate("b"))
	snap := ts.Resolve(none)

	eq(t, "from snapshot tools", toolIDs(filterToolsByActiveNames(snap.CallModel.Tools, snap.CallModel.ActiveTools)), snap.Enabled)
	// Passing all tools with the snapshot's ActiveTools gives the same client
	// subset (server tools are always kept by the filter).
	eq(t, "from all tools", toolIDs(filterToolsByActiveNames(ts.Tools(), snap.CallModel.ActiveTools)), []string{"a", "server:web_search_2025_08_26", "c"})
}
