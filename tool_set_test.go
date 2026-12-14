package agent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

func toolSetMakeTool(t *testing.T, name string) Tool {
	t.Helper()
	tool, err := NewTool(ToolConfig[struct{}]{
		Name:        name,
		Description: name + " tool",
		Execute: func(context.Context, struct{}, ToolExecuteContext) (any, error) {
			return map[string]any{"name": name}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tool
}

func toolSetWebSearch(id string) Tool {
	return NewServerTool(ServerToolConfig{
		Name: "web_search",
		Config: components.CreateResponsesRequestToolUnionWebSearch20250826(
			components.WebSearchServerTool{Type: components.WebSearchServerToolTypeWebSearch20250826},
		),
		ID: id,
	})
}

func toolSetDatetime() Tool {
	return NewServerTool(ServerToolConfig{
		Name: "datetime",
		Config: components.CreateResponsesRequestToolUnionOpenrouterDatetime(
			components.DatetimeServerTool{Type: components.DatetimeServerToolTypeOpenrouterDatetime},
		),
	})
}

// toolSetHandWrittenServer is a server tool without ServerToolID().
type toolSetHandWrittenServer struct{ Tool }

func (toolSetHandWrittenServer) ToolName() string   { return "custom_search" }
func (toolSetHandWrittenServer) ToolType() ToolType { return ToolTypeServer }

func toolSetABC(t *testing.T) (Tool, Tool, Tool) {
	return toolSetMakeTool(t, "a"), toolSetMakeTool(t, "b"), toolSetMakeTool(t, "c")
}

// toolSetMust panics on error (a panic fails the calling test); it exists so
// multi-value calls can be passed through directly.
func toolSetMust(ts *ToolSet, err error) *ToolSet {
	if err != nil {
		panic(err)
	}
	return ts
}

func toolSetResolve(t *testing.T, ts *ToolSet, in ActivationInput) *ResolvedToolSnapshot {
	t.Helper()
	s, err := ts.Resolve(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func toolSetResolveSit(t *testing.T, ts *ToolSet, name string, in ActivationInput) *ResolvedToolSnapshot {
	t.Helper()
	s, err := ts.ResolveSituation(context.Background(), name, in)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func toolSetEq(t *testing.T, label string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %#v, want %#v", label, got, want)
	}
}

func toolSetErrContains(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), sub) {
		t.Fatalf("error = %v, want containing %q", err, sub)
	}
}

func toolSetConst(v bool) ActivationPredicate {
	return func(context.Context, ActivationInput) (bool, error) { return v, nil }
}

func toolSetNames(tools []Tool) []string {
	out := []string{}
	for _, tl := range tools {
		out = append(out, ToolSetID(tl))
	}
	return out
}

func TestToolSetCreatePreservesOrderAndRejectsDuplicates(t *testing.T) {
	a, b, c := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}}))
	toolSetEq(t, "Tools", ts.Tools(), []Tool{a, b, c})
	toolSetEq(t, "IDs", ts.IDs(), []string{"a", "b", "c"})

	_, err := CreateToolSet(ToolSetConfig{Tools: []Tool{a, toolSetMakeTool(t, "a")}})
	toolSetErrContains(t, err, `duplicate tool ID: "a"`)

	_, err = CreateToolSet(ToolSetConfig{Tools: []Tool{a, nil}})
	toolSetErrContains(t, err, "nil")
}

func TestToolSetEmpty(t *testing.T) {
	ts := toolSetMust(CreateToolSet(ToolSetConfig{}))
	s := toolSetResolve(t, ts, ActivationInput{})
	toolSetEq(t, "Tools", s.Tools, []Tool{})
	toolSetEq(t, "ActiveTools", s.ActiveTools, []string{})
	toolSetEq(t, "Enabled", s.Enabled, []string{})
	toolSetEq(t, "Disabled", s.Disabled, []string{})
	toolSetEq(t, "StatusByTool", s.StatusByTool, map[string]ToolStatusEntry{})
	if s.CallModel.ActiveTools == nil {
		t.Fatal("CallModel.ActiveTools must be non-nil (nil means no filter)")
	}
}

func TestToolSetDefaultsAllActive(t *testing.T) {
	a, b, _ := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	s := toolSetResolve(t, ts, ActivationInput{})
	toolSetEq(t, "Tools", s.Tools, []Tool{a, b})
	toolSetEq(t, "ActiveTools", s.ActiveTools, []string{"a", "b"})
	toolSetEq(t, "Enabled", s.Enabled, []string{"a", "b"})
	toolSetEq(t, "Disabled", s.Disabled, []string{})
	toolSetEq(t, "StatusByTool", s.StatusByTool, map[string]ToolStatusEntry{
		"a": {Enabled: true, Reason: StatusReasonDefault},
		"b": {Enabled: true, Reason: StatusReasonDefault},
	})
}

func TestToolSetActivateDeactivate(t *testing.T) {
	a, b, c := toolSetABC(t)
	base := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}}))

	ts := toolSetMust(base.Deactivate("b"))
	s := toolSetResolve(t, ts, ActivationInput{})
	toolSetEq(t, "ActiveTools", s.ActiveTools, []string{"a", "c"})
	toolSetEq(t, "Disabled", s.Disabled, []string{"b"})

	ts = toolSetMust(base.Deactivate("a", "b"))
	ts = toolSetMust(ts.Activate("b"))
	toolSetEq(t, "ActiveTools", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"b", "c"})
}

func TestToolSetUnknownIDs(t *testing.T) {
	a := toolSetMakeTool(t, "a")
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a}}))
	_, err := ts.Activate("missing")
	toolSetErrContains(t, err, `unknown tool: "missing"`)
	_, err = ts.Deactivate("a", "missing")
	toolSetErrContains(t, err, `unknown tool: "missing"`)
	_, err = ts.ActivateWhen("missing", toolSetConst(true))
	toolSetErrContains(t, err, `unknown tool: "missing"`)
	_, err = ts.DeactivateWhen("missing", toolSetConst(true))
	toolSetErrContains(t, err, `unknown tool: "missing"`)
	_, err = ts.ActivateWhen("a", nil)
	toolSetErrContains(t, err, "requires a predicate")
	// Original untouched after failed (all-or-nothing) mutations.
	toolSetEq(t, "ActiveTools", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"a"})
}

func TestToolSetActivateWhen(t *testing.T) {
	a, b, _ := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	ts = toolSetMust(ts.ActivateWhen("a", func(_ context.Context, in ActivationInput) (bool, error) {
		return in.Context["enabled"] == true, nil
	}))
	toolSetEq(t, "default", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"b"})
	toolSetEq(t, "enabled", toolSetResolve(t, ts, ActivationInput{Context: map[string]any{"enabled": true}}).ActiveTools, []string{"a", "b"})
}

func TestToolSetActivateWhenMap(t *testing.T) {
	a, b, _ := toolSetABC(t)
	base := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	ts := toolSetMust(base.ActivateWhenMap(map[string]ActivationPredicate{"a": toolSetConst(true), "b": toolSetConst(false)}))
	toolSetEq(t, "ActiveTools", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"a"})

	_, err := base.ActivateWhenMap(map[string]ActivationPredicate{"a": toolSetConst(true), "nope": toolSetConst(true)})
	toolSetErrContains(t, err, `unknown tool: "nope"`)
	toolSetEq(t, "base untouched", toolSetResolve(t, base, ActivationInput{}).ActiveTools, []string{"a", "b"})

	// Nil predicates in a map are skipped, not errors.
	ts = toolSetMust(base.ActivateWhenMap(map[string]ActivationPredicate{"a": nil, "b": toolSetConst(false)}))
	toolSetEq(t, "nil skipped", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"a"})
}

func TestToolSetDeactivateWhen(t *testing.T) {
	a, b, _ := toolSetABC(t)
	base := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	ts := toolSetMust(base.DeactivateWhen("a", toolSetConst(true)))
	toolSetEq(t, "single", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"b"})
	ts = toolSetMust(base.DeactivateWhen("a", toolSetConst(false)))
	toolSetEq(t, "false keeps active", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"a", "b"})
	ts = toolSetMust(base.DeactivateWhenMap(map[string]ActivationPredicate{"a": toolSetConst(true), "b": toolSetConst(false)}))
	toolSetEq(t, "map", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"b"})
}

func TestToolSetLastCallWins(t *testing.T) {
	a, b, _ := toolSetABC(t)
	base := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	ts := toolSetMust(base.Activate("a"))
	ts = toolSetMust(ts.DeactivateWhen("a", toolSetConst(true)))
	toolSetEq(t, "ts1", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"b"})

	ts2 := toolSetMust(base.DeactivateWhen("a", toolSetConst(true)))
	ts2 = toolSetMust(ts2.Activate("a"))
	toolSetEq(t, "ts2", toolSetResolve(t, ts2, ActivationInput{}).ActiveTools, []string{"a", "b"})
}

func TestToolSetImmutableVsMutable(t *testing.T) {
	a, b, _ := toolSetABC(t)
	base := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	next := toolSetMust(base.Deactivate("a"))
	if next == base {
		t.Fatal("immutable mutator returned receiver")
	}
	toolSetEq(t, "base", toolSetResolve(t, base, ActivationInput{}).ActiveTools, []string{"a", "b"})
	toolSetEq(t, "next", toolSetResolve(t, next, ActivationInput{}).ActiveTools, []string{"b"})

	mut := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}, Mutable: true}))
	same := toolSetMust(mut.Deactivate("a"))
	if same != mut || !mut.IsMutable() {
		t.Fatal("mutable mutator must return receiver")
	}
	toolSetEq(t, "mutable", toolSetResolve(t, mut, ActivationInput{}).ActiveTools, []string{"b"})
}

func TestToolSetClone(t *testing.T) {
	a, b, _ := toolSetABC(t)
	immutable := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	immutable = toolSetMust(immutable.Deactivate("a"))
	mutableCopy := immutable.CloneWithMode(true)
	if _, err := mutableCopy.Activate("a"); err != nil {
		t.Fatal(err)
	}
	toolSetEq(t, "copy", toolSetResolve(t, mutableCopy, ActivationInput{}).ActiveTools, []string{"a", "b"})
	toolSetEq(t, "original", toolSetResolve(t, immutable, ActivationInput{}).ActiveTools, []string{"b"})

	mut := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}, Mutable: true}))
	c := mut.Clone()
	if !c.IsMutable() || c == mut {
		t.Fatal("Clone must inherit mode and be a distinct instance")
	}
	if _, err := c.Deactivate("b"); err != nil {
		t.Fatal(err)
	}
	toolSetEq(t, "source unaffected", toolSetResolve(t, mut, ActivationInput{}).ActiveTools, []string{"a", "b"})
	if mut.CloneWithMode(false).IsMutable() {
		t.Fatal("CloneWithMode(false) must be immutable")
	}
}

func TestToolSetResolveInputs(t *testing.T) {
	a := toolSetMakeTool(t, "a")
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a}}))
	empty := toolSetMust(ts.ActivateWhen("a", func(_ context.Context, in ActivationInput) (bool, error) {
		return in.State == nil && in.Context == nil, nil
	}))
	toolSetEq(t, "zero input", toolSetResolve(t, empty, ActivationInput{}).ActiveTools, []string{"a"})

	state := &ConversationState{ID: "conv_test", Status: ConversationStatusComplete}
	var got ActivationInput
	calls := 0
	spy := toolSetMust(ts.ActivateWhen("a", func(_ context.Context, in ActivationInput) (bool, error) {
		calls++
		got = in
		return true, nil
	}))
	in := ActivationInput{State: state, Context: map[string]any{"foo": "bar"}}
	toolSetResolve(t, spy, in)
	if calls != 1 || got.State != state || got.Context["foo"] != "bar" {
		t.Fatalf("predicate called %d times with %#v", calls, got)
	}

	viaResolve := toolSetResolve(t, spy, in)
	viaInfer, err := spy.InferTools(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	toolSetEq(t, "InferTools", viaInfer, viaResolve)
}

func TestToolSetPredicateErrorsAndCancellation(t *testing.T) {
	a, b, _ := toolSetABC(t)
	boom := errors.New("boom")
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))
	ts = toolSetMust(ts.ActivateWhen("b", func(context.Context, ActivationInput) (bool, error) { return false, boom }))
	_, err := ts.Resolve(context.Background(), ActivationInput{})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want wrapping boom", err)
	}
	toolSetErrContains(t, err, `"b"`)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok := toolSetMust(ts.ActivateWhen("b", toolSetConst(true)))
	if _, err := ok.Resolve(ctx, ActivationInput{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// Static-only sets never evaluate predicates, so cancellation is irrelevant.
	static := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a}}))
	if _, err := static.Resolve(ctx, ActivationInput{}); err != nil {
		t.Fatal(err)
	}
}

func TestToolSetStatusByTool(t *testing.T) {
	a, b, c := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}}))
	ts = toolSetMust(ts.Deactivate("b"))
	ts = toolSetMust(ts.ActivateWhen("c", toolSetConst(true)))
	s := toolSetResolve(t, ts, ActivationInput{})
	toolSetEq(t, "StatusByTool", s.StatusByTool, map[string]ToolStatusEntry{
		"a": {Enabled: true, Reason: StatusReasonDefault},
		"b": {Enabled: false, Reason: StatusReasonDeactivate, Directive: ActivationDirectiveDeactivate},
		"c": {Enabled: true, Reason: StatusReasonActivateWhen, Directive: ActivationDirectiveActivateWhen, Predicate: true},
	})
	toolSetEq(t, "Enabled", s.Enabled, []string{"a", "c"})
	toolSetEq(t, "Disabled", s.Disabled, []string{"b"})

	// Prototype-sensitive names are ordinary keys in Go, but keep the parity case.
	p, ctor, proto := toolSetMakeTool(t, "__proto__"), toolSetMakeTool(t, "constructor"), toolSetMakeTool(t, "prototype")
	ts2 := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{p, ctor, proto}}))
	ts2 = toolSetMust(ts2.Activate("__proto__"))
	ts2 = toolSetMust(ts2.Deactivate("prototype"))
	ts2 = toolSetMust(ts2.ActivateWhen("constructor", toolSetConst(false)))
	s2 := toolSetResolve(t, ts2, ActivationInput{})
	toolSetEq(t, "__proto__", s2.StatusByTool["__proto__"], ToolStatusEntry{Enabled: true, Reason: StatusReasonActivate, Directive: ActivationDirectiveActivate})
	toolSetEq(t, "constructor", s2.StatusByTool["constructor"], ToolStatusEntry{Enabled: false, Reason: StatusReasonActivateWhen, Directive: ActivationDirectiveActivateWhen, Predicate: true})
	toolSetEq(t, "Disabled", s2.Disabled, []string{"constructor", "prototype"})
	// Conditional id resolved false lands in Disabled.
	toolSetEq(t, "Enabled", s2.Enabled, []string{"__proto__"})
}

func TestToolSetServerTools(t *testing.T) {
	a, b, _ := toolSetABC(t)
	web := toolSetWebSearch("")
	dt := toolSetDatetime()
	toolSetEq(t, "web id", ToolSetID(web), "server:web_search_2025_08_26")
	toolSetEq(t, "datetime id", ToolSetID(dt), "server:openrouter:datetime")

	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, web, b, dt}}))
	toolSetEq(t, "Tools", ts.Tools(), []Tool{a, web, b, dt})

	d := toolSetMust(ts.Deactivate("a"))
	s := toolSetResolve(t, d, ActivationInput{})
	toolSetEq(t, "Tools", s.Tools, []Tool{web, b, dt})
	toolSetEq(t, "ActiveTools (no server ids)", s.ActiveTools, []string{"b"})
	toolSetEq(t, "Enabled", s.Enabled, []string{"server:web_search_2025_08_26", "b", "server:openrouter:datetime"})
	toolSetEq(t, "web status", s.StatusByTool["server:web_search_2025_08_26"], ToolStatusEntry{Enabled: true, Reason: StatusReasonDefault})

	d = toolSetMust(ts.Deactivate("server:web_search_2025_08_26"))
	s = toolSetResolve(t, d, ActivationInput{})
	toolSetEq(t, "Tools", s.Tools, []Tool{a, b, dt})
	toolSetEq(t, "Disabled", s.Disabled, []string{"server:web_search_2025_08_26"})
	toolSetEq(t, "status", s.StatusByTool["server:web_search_2025_08_26"], ToolStatusEntry{Enabled: false, Reason: StatusReasonDeactivate, Directive: ActivationDirectiveDeactivate})

	// Raw type string / tool name are not ids.
	_, err := ts.Activate("web_search_2025_08_26")
	toolSetErrContains(t, err, "unknown tool")
	_, err = ts.Activate("web_search")
	toolSetErrContains(t, err, "unknown tool")

	// Duplicate default server ids.
	_, err = CreateToolSet(ToolSetConfig{Tools: []Tool{web, toolSetWebSearch("")}})
	toolSetErrContains(t, err, `duplicate tool ID: "server:web_search_2025_08_26"`)
}

func TestToolSetServerToolCustomID(t *testing.T) {
	a := toolSetMakeTool(t, "a")
	public := toolSetWebSearch("server:public_search")
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, public, toolSetWebSearch("")}}))
	toolSetEq(t, "Enabled", toolSetResolve(t, ts, ActivationInput{}).Enabled, []string{"a", "server:public_search", "server:web_search_2025_08_26"})

	only := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, public}}))
	d := toolSetMust(only.Deactivate("server:public_search"))
	s := toolSetResolve(t, d, ActivationInput{})
	toolSetEq(t, "Enabled", s.Enabled, []string{"a"})
	toolSetEq(t, "Disabled", s.Disabled, []string{"server:public_search"})
	// The synthesized default was never this tool's id.
	_, err := only.Deactivate("server:web_search_2025_08_26")
	toolSetErrContains(t, err, "unknown tool")
}

func TestToolSetHandWrittenServerToolFallbackID(t *testing.T) {
	a := toolSetMakeTool(t, "a")
	hw := toolSetHandWrittenServer{}
	id := "server:custom_search"
	toolSetEq(t, "id", ToolSetID(hw), id)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, hw}}))
	ts = toolSetMust(ts.Deactivate(id))
	s := toolSetResolve(t, ts, ActivationInput{})
	toolSetEq(t, "Enabled", s.Enabled, []string{"a"})
	toolSetEq(t, "Disabled", s.Disabled, []string{id})
	toolSetEq(t, "Tools", s.Tools, []Tool{a})
}

func TestToolSetSituationsStatic(t *testing.T) {
	a, b, c := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}}))
	ts = toolSetMust(ts.Deactivate("c"))
	ts = toolSetMust(ts.DefineSituations(map[string]SituationConfig{
		"guest": {Enabled: []string{"a"}, Disabled: []string{"b", "c"}},
		"full":  {Enabled: []string{"a", "b", "c"}},
	}))
	toolSetEq(t, "SituationNames", ts.SituationNames(), []string{"full", "guest"})

	g := toolSetResolveSit(t, ts, "guest", ActivationInput{})
	toolSetEq(t, "Tools", g.Tools, []Tool{a})
	toolSetEq(t, "ActiveTools", g.ActiveTools, []string{"a"})
	toolSetEq(t, "Enabled", g.Enabled, []string{"a"})
	toolSetEq(t, "Disabled", g.Disabled, []string{"b", "c"})
	toolSetEq(t, "StatusByTool", g.StatusByTool, map[string]ToolStatusEntry{
		"a": {Enabled: true, Reason: StatusReasonSituation, Directive: ActivationDirectiveActivate},
		"b": {Enabled: false, Reason: StatusReasonSituation, Directive: ActivationDirectiveDeactivate},
		"c": {Enabled: false, Reason: StatusReasonSituation, Directive: ActivationDirectiveDeactivate},
	})
	toolSetEq(t, "full", toolSetResolveSit(t, ts, "full", ActivationInput{}).Tools, []Tool{a, b, c})
	// Base resolve is unaffected by situations.
	toolSetEq(t, "base", toolSetResolve(t, ts, ActivationInput{}).ActiveTools, []string{"a", "b"})
}

func TestToolSetSituationsConditional(t *testing.T) {
	a, b, c := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}}))
	ts = toolSetMust(ts.DefineSituations(map[string]SituationConfig{
		"authed": {
			Enabled:  []string{"a"},
			Disabled: []string{"b"},
			Conditional: map[string]SituationConditionalRule{
				"c": {Predicate: func(_ context.Context, in ActivationInput) (bool, error) {
					return in.Context["admin"] == true, nil
				}},
			},
		},
	}))
	denied := toolSetResolveSit(t, ts, "authed", ActivationInput{Context: map[string]any{"admin": false}})
	toolSetEq(t, "Tools", denied.Tools, []Tool{a})
	toolSetEq(t, "Disabled", denied.Disabled, []string{"b", "c"})
	toolSetEq(t, "c", denied.StatusByTool["c"], ToolStatusEntry{Enabled: false, Reason: StatusReasonSituation, Directive: ActivationDirectiveActivateWhen, Predicate: true})
	allowed := toolSetResolveSit(t, ts, "authed", ActivationInput{Context: map[string]any{"admin": true}})
	toolSetEq(t, "Tools", allowed.Tools, []Tool{a, c})
	toolSetEq(t, "Enabled", allowed.Enabled, []string{"a", "c"})

	g := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a}}))
	g = toolSetMust(g.DefineSituations(map[string]SituationConfig{
		"guarded": {Conditional: map[string]SituationConditionalRule{
			"a": {Mode: SituationModeDeactivateWhen, Predicate: func(_ context.Context, in ActivationInput) (bool, error) {
				return in.Context["blocked"] == true, nil
			}},
		}},
	}))
	toolSetEq(t, "unblocked", toolSetResolveSit(t, g, "guarded", ActivationInput{}).Enabled, []string{"a"})
	blocked := toolSetResolveSit(t, g, "guarded", ActivationInput{Context: map[string]any{"blocked": true}})
	toolSetEq(t, "Disabled", blocked.Disabled, []string{"a"})
	toolSetEq(t, "a", blocked.StatusByTool["a"], ToolStatusEntry{Enabled: false, Reason: StatusReasonSituation, Directive: ActivationDirectiveDeactivateWhen, Predicate: true})

	// Predicate errors propagate from situations too.
	boom := errors.New("boom")
	e := toolSetMust(g.DefineSituations(map[string]SituationConfig{
		"err": {Conditional: map[string]SituationConditionalRule{
			"a": {Predicate: func(context.Context, ActivationInput) (bool, error) { return true, boom }},
		}},
	}))
	if _, err := e.ResolveSituation(context.Background(), "err", ActivationInput{}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
}

func TestToolSetSituationsValidation(t *testing.T) {
	a, b, _ := toolSetABC(t)
	base := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b}}))

	_, err := base.DefineSituations(map[string]SituationConfig{"bad": {Enabled: []string{"nope"}}})
	toolSetErrContains(t, err, `unknown tool: "nope"`)
	_, err = base.DefineSituations(map[string]SituationConfig{"bad": {Enabled: []string{"a"}, Disabled: []string{"a"}}})
	toolSetErrContains(t, err, `lists tool "a" more than once`)
	_, err = base.DefineSituations(map[string]SituationConfig{"bad": {
		Enabled:     []string{"a"},
		Conditional: map[string]SituationConditionalRule{"a": {Predicate: toolSetConst(true)}},
	}})
	toolSetErrContains(t, err, `lists tool "a" more than once`)

	want := `situation "checkout": conditional rule for tool "a" must be a function or { mode, predicate } object`
	_, err = base.DefineSituations(map[string]SituationConfig{"checkout": {
		Conditional: map[string]SituationConditionalRule{"a": {Mode: SituationModeActivateWhen}},
	}})
	toolSetErrContains(t, err, want)
	_, err = base.DefineSituations(map[string]SituationConfig{"checkout": {
		Conditional: map[string]SituationConditionalRule{"a": {Mode: "sometimes", Predicate: toolSetConst(true)}},
	}})
	toolSetErrContains(t, err, want)

	// Zero-value rules are ignored (upstream: undefined entries).
	opt := toolSetMust(base.DefineSituations(map[string]SituationConfig{"optional": {
		Conditional: map[string]SituationConditionalRule{"a": {}, "b": {Predicate: toolSetConst(false)}},
	}}))
	toolSetEq(t, "optional", toolSetResolveSit(t, opt, "optional", ActivationInput{}).ActiveTools, []string{"a"})

	_, err = opt.ResolveSituation(context.Background(), "missing", ActivationInput{})
	toolSetErrContains(t, err, `unknown situation: "missing"`)

	// Redefining replaces the registry.
	re := toolSetMust(opt.DefineSituations(map[string]SituationConfig{"other": {}}))
	_, err = re.ResolveSituation(context.Background(), "optional", ActivationInput{})
	toolSetErrContains(t, err, `unknown situation: "optional"`)
	// Immutable: opt keeps its situation.
	toolSetResolveSit(t, opt, "optional", ActivationInput{})
}

func TestToolSetSituationLeavesUnmentionedOnBase(t *testing.T) {
	a, b, c := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}}))
	ts = toolSetMust(ts.Deactivate("c"))
	ts = toolSetMust(ts.DefineSituations(map[string]SituationConfig{"onlyB": {Disabled: []string{"b"}}}))
	s := toolSetResolveSit(t, ts, "onlyB", ActivationInput{})
	toolSetEq(t, "Enabled", s.Enabled, []string{"a"})
	toolSetEq(t, "Disabled", s.Disabled, []string{"b", "c"})
	toolSetEq(t, "c status", s.StatusByTool["c"].Reason, StatusReasonDeactivate)

	// Directives added after DefineSituations still carry the situations.
	ts = toolSetMust(ts.Deactivate("a"))
	toolSetEq(t, "after", toolSetResolveSit(t, ts, "onlyB", ActivationInput{}).Enabled, []string{})
}

func TestToolSetCallModelShape(t *testing.T) {
	a, b, c := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}}))
	ts = toolSetMust(ts.Deactivate("b"))
	s := toolSetResolve(t, ts, ActivationInput{})
	toolSetEq(t, "CallModel.Tools", s.CallModel.Tools, []Tool{a, c})
	toolSetEq(t, "CallModel.ActiveTools", s.CallModel.ActiveTools, []string{"a", "c"})
	// Feeding the snapshot through FilterToolsByActive is a no-op.
	toolSetEq(t, "roundtrip", FilterToolsByActive(s.CallModel.Tools, s.CallModel.ActiveTools), []Tool{a, c})

	// CallModel slices are independent copies.
	s.CallModel.ActiveTools[0] = "zzz"
	toolSetEq(t, "ActiveTools", s.ActiveTools, []string{"a", "c"})

	// Fully deactivated set -> filter collapses to nil (omit wire tools).
	off := toolSetMust(ts.Deactivate("a", "b", "c"))
	so := toolSetResolve(t, off, ActivationInput{})
	if so.CallModel.ActiveTools == nil || len(so.CallModel.Tools) != 0 {
		t.Fatalf("unexpected off snapshot %#v", so.CallModel)
	}
	if got := FilterToolsByActive(so.CallModel.Tools, so.CallModel.ActiveTools); got != nil {
		t.Fatalf("want nil, got %#v", got)
	}
}

func TestToolSetConcurrentMutableUse(t *testing.T) {
	a, b, c := toolSetABC(t)
	ts := toolSetMust(CreateToolSet(ToolSetConfig{Tools: []Tool{a, b, c}, Mutable: true}))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if i%2 == 0 {
					_, _ = ts.Deactivate("a")
					_, _ = ts.ActivateWhen("b", toolSetConst(j%2 == 0))
					_, _ = ts.DefineSituations(map[string]SituationConfig{"s": {Enabled: []string{"c"}}})
				} else {
					if _, err := ts.Resolve(context.Background(), ActivationInput{}); err != nil {
						t.Error(err)
					}
					_ = ts.Clone()
					_, _ = ts.ResolveSituation(context.Background(), "s", ActivationInput{})
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestFilterToolsByActive(t *testing.T) {
	a, b, _ := toolSetABC(t)
	web := toolSetWebSearch("")

	toolSetEq(t, "only active", toolSetNames(FilterToolsByActive([]Tool{a, b}, []string{"a"})), []string{"a"})
	toolSetEq(t, "unknown ignored", toolSetNames(FilterToolsByActive([]Tool{a, b}, []string{"a", "missing"})), []string{"a"})
	toolSetEq(t, "nil = all", toolSetNames(FilterToolsByActive([]Tool{a, b}, nil)), []string{"a", "b"})
	toolSetEq(t, "order preserved", toolSetNames(FilterToolsByActive([]Tool{a, b}, []string{"b", "a"})), []string{"a", "b"})
	toolSetEq(t, "server always kept", toolSetNames(FilterToolsByActive([]Tool{a, web, b}, []string{"b"})), []string{"server:web_search_2025_08_26", "b"})
	toolSetEq(t, "server kept under empty filter", toolSetNames(FilterToolsByActive([]Tool{a, web}, []string{})), []string{"server:web_search_2025_08_26"})

	if got := FilterToolsByActive([]Tool{a, b}, []string{"missing"}); got != nil {
		t.Fatalf("filtered-to-empty must be nil, got %#v", got)
	}
	if got := FilterToolsByActive([]Tool{a, b}, []string{}); got != nil {
		t.Fatalf("empty non-nil filter removes all client tools, got %#v", got)
	}
	if got := FilterToolsByActive([]Tool{}, nil); got != nil {
		t.Fatalf("explicitly empty tools must be nil, got %#v", got)
	}
}

func TestFilterToolsByIDs(t *testing.T) {
	a, b, _ := toolSetABC(t)
	web := toolSetWebSearch("")
	got := FilterToolsByIDs([]Tool{a, web, b}, []string{"b", "server:web_search_2025_08_26", "nope"})
	toolSetEq(t, "ids", toolSetNames(got), []string{"server:web_search_2025_08_26", "b"})
	if out := FilterToolsByIDs([]Tool{a}, nil); out == nil || len(out) != 0 {
		t.Fatalf("want empty non-nil, got %#v", out)
	}
}
