package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// Ports packages/agent/tests/unit/tool-set.test.ts. Type-level
// (expectTypeOf) assertions have no Go equivalent; their runtime halves are
// ported.

type emptyInput struct{}

func makeSetTool(name string) Tool {
	return MustNewTool(ToolConfig[emptyInput]{
		Name:        name,
		Description: name + " tool",
		Execute: func(context.Context, emptyInput, ToolExecuteContext) (any, error) {
			return map[string]any{"name": name}, nil
		},
	})
}

var (
	tsA = makeSetTool("a")
	tsB = makeSetTool("b")
	tsC = makeSetTool("c")
)

type ctxMap = map[string]any

func newSet(t *testing.T, mutable bool, tools ...Tool) *ToolSet[ctxMap] {
	t.Helper()
	ts, err := CreateToolSet[ctxMap](ToolSetConfig{Tools: tools, Mutable: mutable})
	if err != nil {
		t.Fatalf("CreateToolSet: %v", err)
	}
	return ts
}

// must unwraps (v, err) for chaining; an unexpected error panics, which
// fails the calling test with the error text.
func must[T any](v T, err error) T {
	if err != nil {
		panic("unexpected error: " + err.Error())
	}
	return v
}

func toolIDs(tools []Tool) []string {
	out := make([]string, 0, len(tools))
	for _, tl := range tools {
		out = append(out, ToolSetID(tl))
	}
	return out
}

func eq(t *testing.T, label string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %#v, want %#v", label, got, want)
	}
}

func wantErr(t *testing.T, err, sentinel error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error matching %q, got nil", substr)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("error %v does not wrap %v", err, sentinel)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not contain %q", err.Error(), substr)
	}
}

func datetimeServerTool() components.ResponsesRequestToolUnion {
	return components.CreateResponsesRequestToolUnionOpenrouterDatetime(
		components.DatetimeServerTool{Type: components.DatetimeServerToolTypeOpenrouterDatetime},
	)
}

var none = ActivationInput[ctxMap]{}

// ─── createToolSet ──────────────────────────────────────────────────────────

func TestToolSetPreservesToolOrder(t *testing.T) {
	ts := newSet(t, false, tsA, tsB, tsC)
	eq(t, "Tools", toolIDs(ts.Tools()), []string{"a", "b", "c"})
}

func TestToolSetRejectsDuplicateNames(t *testing.T) {
	_, err := CreateToolSet[ctxMap](ToolSetConfig{Tools: []Tool{tsA, makeSetTool("a")}})
	wantErr(t, err, ErrToolSetDuplicateID, `duplicate tool ID: "a"`)
}

func TestToolSetRejectsNilTool(t *testing.T) {
	_, err := CreateToolSet[ctxMap](ToolSetConfig{Tools: []Tool{tsA, nil}})
	wantErr(t, err, ErrToolSetNilTool, "index 1")
}

func TestToolSetEmpty(t *testing.T) {
	ts := newSet(t, false)
	eq(t, "Tools", len(ts.Tools()), 0)
	snap := ts.Resolve(none)
	eq(t, "tools", snap.Tools, []Tool{})
	eq(t, "activeTools", snap.ActiveTools, []string{})
	eq(t, "enabled", snap.Enabled, []string{})
	eq(t, "disabled", snap.Disabled, []string{})
	eq(t, "statusByTool", snap.StatusByTool, map[string]ToolStatusEntry{})
}

func TestToolSetDefaultsAllActive(t *testing.T) {
	snap := newSet(t, false, tsA, tsB).Resolve(none)
	eq(t, "tools", snap.Tools, []Tool{tsA, tsB})
	eq(t, "activeTools", snap.ActiveTools, []string{"a", "b"})
	eq(t, "enabled", snap.Enabled, []string{"a", "b"})
	eq(t, "disabled", snap.Disabled, []string{})
	eq(t, "statusByTool", snap.StatusByTool, map[string]ToolStatusEntry{
		"a": {Enabled: true, Reason: StatusReasonDefault},
		"b": {Enabled: true, Reason: StatusReasonDefault},
	})
}

// ─── activate / deactivate ──────────────────────────────────────────────────

func TestToolSetActivateDeactivate(t *testing.T) {
	ts := must(newSet(t, false, tsA, tsB, tsC).Deactivate("b"))
	eq(t, "activeTools", ts.Resolve(none).ActiveTools, []string{"a", "c"})
	eq(t, "disabled", ts.Resolve(none).Disabled, []string{"b"})

	ts2 := must(must(newSet(t, false, tsA, tsB, tsC).Deactivate("a", "b")).Activate("b"))
	eq(t, "activeTools", ts2.Resolve(none).ActiveTools, []string{"b", "c"})
}

func TestToolSetUnknownNames(t *testing.T) {
	ts := newSet(t, false, tsA)
	_, err := ts.Activate("missing")
	wantErr(t, err, ErrToolSetUnknownTool, `unknown tool: "missing"`)
	_, err = ts.Deactivate("a", "missing")
	wantErr(t, err, ErrToolSetUnknownTool, `unknown tool: "missing"`)
	// Validation precedes mutation: nothing applied.
	eq(t, "activeTools", ts.Resolve(none).ActiveTools, []string{"a"})

	mut := newSet(t, true, tsA, tsB)
	if _, err := mut.Deactivate("a", "missing"); err == nil {
		t.Fatal("expected error")
	}
	eq(t, "mutable untouched", mut.Resolve(none).ActiveTools, []string{"a", "b"})
}

// ─── activateWhen / deactivateWhen ──────────────────────────────────────────

func TestToolSetActivateWhen(t *testing.T) {
	ts := must(newSet(t, false, tsA, tsB).ActivateWhen("a", func(in ActivationInput[ctxMap]) bool {
		return in.Context["enabled"] == true
	}))
	eq(t, "no ctx", ts.Resolve(none).ActiveTools, []string{"b"})
	eq(t, "ctx", ts.Resolve(ActivationInput[ctxMap]{Context: ctxMap{"enabled": true}}).ActiveTools, []string{"a", "b"})

	m := must(newSet(t, false, tsA, tsB).ActivateWhenMap(map[string]ActivationPredicate[ctxMap]{
		"a": func(ActivationInput[ctxMap]) bool { return true },
		"b": func(ActivationInput[ctxMap]) bool { return false },
	}))
	eq(t, "map", m.Resolve(none).ActiveTools, []string{"a"})
}

func TestToolSetActivateWhenMapValidatesBeforeApplying(t *testing.T) {
	ts := newSet(t, false, tsA, tsB)
	_, err := ts.ActivateWhenMap(map[string]ActivationPredicate[ctxMap]{
		"a":    func(ActivationInput[ctxMap]) bool { return true },
		"nope": func(ActivationInput[ctxMap]) bool { return true },
	})
	wantErr(t, err, ErrToolSetUnknownTool, `unknown tool: "nope"`)
	eq(t, "original", ts.Resolve(none).ActiveTools, []string{"a", "b"})
}

func TestToolSetConditionalPredicateValidation(t *testing.T) {
	ts := newSet(t, false, tsA)
	_, err := ts.ActivateWhen("a", nil)
	wantErr(t, err, ErrToolSetMissingPredicate, "requires a predicate")
	// Predicate is checked before the name, as upstream.
	_, err = ts.DeactivateWhen("missing", nil)
	wantErr(t, err, ErrToolSetMissingPredicate, "requires a predicate")
	// Nil map entries are skipped (upstream filters non-functions), even for
	// unknown names.
	got := must(ts.DeactivateWhenMap(map[string]ActivationPredicate[ctxMap]{"missing": nil}))
	eq(t, "skip nil", got.Resolve(none).ActiveTools, []string{"a"})
}

func TestToolSetDeactivateWhen(t *testing.T) {
	ts := must(newSet(t, false, tsA, tsB).DeactivateWhen("a", func(ActivationInput[ctxMap]) bool { return true }))
	eq(t, "activeTools", ts.Resolve(none).ActiveTools, []string{"b"})

	m := must(newSet(t, false, tsA, tsB).DeactivateWhenMap(map[string]ActivationPredicate[ctxMap]{
		"a": func(ActivationInput[ctxMap]) bool { return true },
		"b": func(ActivationInput[ctxMap]) bool { return false },
	}))
	eq(t, "map", m.Resolve(none).ActiveTools, []string{"b"})
}

func TestToolSetLastCallWins(t *testing.T) {
	yes := func(ActivationInput[ctxMap]) bool { return true }
	ts := must(must(newSet(t, false, tsA, tsB).Activate("a")).DeactivateWhen("a", yes))
	eq(t, "activate then deactivateWhen", ts.Resolve(none).ActiveTools, []string{"b"})

	ts2 := must(must(newSet(t, false, tsA, tsB).DeactivateWhen("a", yes)).Activate("a"))
	eq(t, "deactivateWhen then activate", ts2.Resolve(none).ActiveTools, []string{"a", "b"})
}

// ─── immutability vs mutability / clone ─────────────────────────────────────

func TestToolSetImmutableByDefault(t *testing.T) {
	base := newSet(t, false, tsA, tsB)
	next := must(base.Deactivate("a"))
	if next == base {
		t.Fatal("immutable mutator returned the receiver")
	}
	eq(t, "base", base.Resolve(none).ActiveTools, []string{"a", "b"})
	eq(t, "next", next.Resolve(none).ActiveTools, []string{"b"})

	// Each immutable step is a distinct instance.
	step := must(next.ActivateWhen("a", func(ActivationInput[ctxMap]) bool { return true }))
	if step == next {
		t.Fatal("ActivateWhen on immutable set returned the receiver")
	}
}

func TestToolSetMutableInPlace(t *testing.T) {
	base := newSet(t, true, tsA, tsB, tsC)
	next := must(base.Deactivate("a"))
	if next != base {
		t.Fatal("mutable mutator must return the receiver")
	}
	eq(t, "base", base.Resolve(none).ActiveTools, []string{"b", "c"})

	// Every alias observes every mutation.
	if r := must(base.Activate("a")); r != base {
		t.Fatal("Activate: not receiver")
	}
	if r := must(base.Deactivate("b")); r != base {
		t.Fatal("Deactivate: not receiver")
	}
	if r := must(base.ActivateWhen("c", func(ActivationInput[ctxMap]) bool { return true })); r != base {
		t.Fatal("ActivateWhen: not receiver")
	}
	if r := must(base.DeactivateWhen("c", func(ActivationInput[ctxMap]) bool { return false })); r != base {
		t.Fatal("DeactivateWhen: not receiver")
	}
	eq(t, "aliases", base.Resolve(none).ActiveTools, []string{"a", "c"})
}

func TestToolSetClone(t *testing.T) {
	immutable := must(newSet(t, false, tsA, tsB).Deactivate("a"))
	mutableCopy := immutable.CloneWithMutable(true)
	if !mutableCopy.Mutable() {
		t.Fatal("clone should be mutable")
	}
	must(mutableCopy.Activate("a"))
	eq(t, "mutable copy", mutableCopy.Resolve(none).ActiveTools, []string{"a", "b"})
	eq(t, "original", immutable.Resolve(none).ActiveTools, []string{"b"})

	// Mode inherited when not overridden.
	mut := newSet(t, true, tsA)
	clone := mut.Clone()
	if after := must(clone.Deactivate("a")); after != clone {
		t.Fatal("clone of mutable set should be mutable")
	}
	eq(t, "source untouched", mut.Resolve(none).ActiveTools, []string{"a"})

	// clone()/CloneWithMutable(false) of an immutable keeps state & mode.
	for _, c := range []*ToolSet[ctxMap]{immutable.Clone(), immutable.CloneWithMutable(false)} {
		if c.Mutable() {
			t.Fatal("clone should stay immutable")
		}
		eq(t, "clone state", c.Resolve(none).ActiveTools, []string{"b"})
	}
}

// ─── resolve / inferTools input shapes ──────────────────────────────────────

func TestToolSetResolveEmptyInput(t *testing.T) {
	ts := must(newSet(t, false, tsA).ActivateWhen("a", func(in ActivationInput[ctxMap]) bool {
		return in.State == nil && in.Context == nil
	}))
	eq(t, "zero input", ts.Resolve(ActivationInput[ctxMap]{}).ActiveTools, []string{"a"})
}

func TestToolSetPassesStateAndContextToPredicate(t *testing.T) {
	var seen []ActivationInput[ctxMap]
	ts := must(newSet(t, false, tsA).ActivateWhen("a", func(in ActivationInput[ctxMap]) bool {
		seen = append(seen, in)
		return true
	}))
	state := &ConversationState{ID: "conv_test", Status: "complete",
		Messages: []components.InputsUnion1{}}
	ts.Resolve(ActivationInput[ctxMap]{State: state, Context: ctxMap{"foo": "bar"}})
	if len(seen) != 1 {
		t.Fatalf("predicate called %d times, want 1", len(seen))
	}
	if seen[0].State != state {
		t.Fatal("predicate did not receive the state")
	}
	eq(t, "context", seen[0].Context, ctxMap{"foo": "bar"})
}

func TestToolSetInferToolsAliasesResolve(t *testing.T) {
	ts := must(newSet(t, false, tsA, tsB).Deactivate("a"))
	eq(t, "InferTools", ts.InferTools(none), ts.Resolve(none))
}

// ─── exhaustive statusByTool ────────────────────────────────────────────────

func TestToolSetStatusByTool(t *testing.T) {
	ts := must(must(newSet(t, false, tsA, tsB, tsC).Deactivate("b")).
		ActivateWhen("c", func(ActivationInput[ctxMap]) bool { return true }))
	snap := ts.Resolve(none)
	eq(t, "statusByTool", snap.StatusByTool, map[string]ToolStatusEntry{
		"a": {Enabled: true, Reason: StatusReasonDefault},
		"b": {Enabled: false, Reason: StatusReasonDeactivate, Directive: DirectiveDeactivate},
		"c": {Enabled: true, Reason: StatusReasonActivateWhen, Directive: DirectiveActivateWhen, Predicate: true},
	})
	eq(t, "enabled", snap.Enabled, []string{"a", "c"})
	eq(t, "disabled", snap.Disabled, []string{"b"})

	// JSON shape matches upstream's (absent directive/predicate keys).
	b, err := json.Marshal(snap.StatusByTool["a"])
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "json", string(b), `{"enabled":true,"reason":"default"}`)
	b, _ = json.Marshal(snap.StatusByTool["c"])
	eq(t, "json", string(b), `{"enabled":true,"reason":"activateWhen","directive":"activateWhen","predicate":true}`)
}

func TestToolSetPrototypeSensitiveIDs(t *testing.T) {
	proto := makeSetTool("__proto__")
	ctor := makeSetTool("constructor")
	prototype := makeSetTool("prototype")
	ts := must(newSet(t, false, tsA, proto, ctor, prototype, tsB).Deactivate("constructor"))
	snap := ts.Resolve(none)
	keys := make([]string, 0)
	for k := range snap.StatusByTool {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	eq(t, "keys", keys, []string{"__proto__", "a", "b", "constructor", "prototype"})
	eq(t, "constructor", snap.StatusByTool["constructor"], ToolStatusEntry{Enabled: false, Reason: StatusReasonDeactivate, Directive: DirectiveDeactivate})
	eq(t, "__proto__", snap.StatusByTool["__proto__"], ToolStatusEntry{Enabled: true, Reason: StatusReasonDefault})
	eq(t, "enabled", snap.Enabled, []string{"a", "__proto__", "prototype", "b"})
	eq(t, "disabled", snap.Disabled, []string{"constructor"})
	eq(t, "tools", snap.Tools, []Tool{tsA, proto, prototype, tsB})
	eq(t, "activeTools", snap.ActiveTools, []string{"a", "__proto__", "prototype", "b"})

	ts2 := must(newSet(t, false, proto, ctor, prototype).Activate("__proto__"))
	ts2 = must(ts2.Deactivate("prototype"))
	ts2 = must(ts2.ActivateWhen("constructor", func(ActivationInput[ctxMap]) bool { return false }))
	s2 := ts2.Resolve(none)
	eq(t, "status", s2.StatusByTool, map[string]ToolStatusEntry{
		"__proto__":   {Enabled: true, Reason: StatusReasonActivate, Directive: DirectiveActivate},
		"constructor": {Enabled: false, Reason: StatusReasonActivateWhen, Directive: DirectiveActivateWhen, Predicate: true},
		"prototype":   {Enabled: false, Reason: StatusReasonDeactivate, Directive: DirectiveDeactivate},
	})
	eq(t, "enabled", s2.Enabled, []string{"__proto__"})
	eq(t, "disabled", s2.Disabled, []string{"constructor", "prototype"})
}

func TestToolSetConditionalFalseLandsInDisabled(t *testing.T) {
	ts := must(must(newSet(t, false, tsA, tsB).Deactivate("b")).
		ActivateWhen("a", func(ActivationInput[ctxMap]) bool { return false }))
	eq(t, "disabled", ts.Resolve(none).Disabled, []string{"a", "b"})
}

func TestToolSetStaticPartitionTools(t *testing.T) {
	snap := must(newSet(t, false, tsA, tsB, tsC).Deactivate("b")).Resolve(none)
	eq(t, "tools", snap.Tools, []Tool{tsA, tsC})
	eq(t, "activeTools", snap.ActiveTools, []string{"a", "c"})
}

// ─── server tools ───────────────────────────────────────────────────────────

func TestToolSetServerToolIDs(t *testing.T) {
	webSearch := NewServerTool(ServerToolConfig{Name: "web_search", Config: webSearchServerTool()})
	datetime := NewServerTool(ServerToolConfig{Config: datetimeServerTool()})
	publicSearch := must(NewServerToolWithID(ServerToolConfig{Config: webSearchServerTool()}, "server:public_search"))

	eq(t, "webSearch id", ToolSetID(webSearch), "server:web_search_2025_08_26")
	eq(t, "datetime id", ToolSetID(datetime), "server:openrouter:datetime")
	eq(t, "publicSearch id", ToolSetID(publicSearch), "server:public_search")
	eq(t, "client id", ToolSetID(tsA), "a")

	// The ID wrapper is still a server tool with the unmodified wire config.
	if !IsServerTool(publicSearch) || publicSearch.ToAPITool().WebSearchServerTool == nil {
		t.Fatal("NewServerToolWithID must preserve the server tool shape")
	}
	_, err := NewServerToolWithID(ServerToolConfig{Config: webSearchServerTool()}, "")
	wantErr(t, err, ErrServerToolEmptyID, "must not be empty")
}

func TestToolSetServerTools(t *testing.T) {
	webSearch := NewServerTool(ServerToolConfig{Name: "web_search", Config: webSearchServerTool()})
	datetime := NewServerTool(ServerToolConfig{Config: datetimeServerTool()})
	const wsID = "server:web_search_2025_08_26"

	t.Run("preserves construction order", func(t *testing.T) {
		ts := newSet(t, false, tsA, webSearch, tsB, datetime)
		eq(t, "Tools", ts.Tools(), []Tool{tsA, webSearch, tsB, datetime})
	})

	t.Run("active server tools in tools/enabled/status but not activeTools", func(t *testing.T) {
		snap := must(newSet(t, false, tsA, webSearch, tsB).Deactivate("a")).Resolve(none)
		eq(t, "tools", snap.Tools, []Tool{webSearch, tsB})
		eq(t, "activeTools", snap.ActiveTools, []string{"b"})
		eq(t, "enabled", snap.Enabled, []string{wsID, "b"})
		eq(t, "status", snap.StatusByTool[wsID], ToolStatusEntry{Enabled: true, Reason: StatusReasonDefault})
	})

	t.Run("deactivate by stable id", func(t *testing.T) {
		snap := must(newSet(t, false, tsA, webSearch, tsB).Deactivate(wsID)).Resolve(none)
		eq(t, "tools", snap.Tools, []Tool{tsA, tsB})
		eq(t, "enabled", snap.Enabled, []string{"a", "b"})
		eq(t, "disabled", snap.Disabled, []string{wsID})
		eq(t, "status", snap.StatusByTool[wsID], ToolStatusEntry{Enabled: false, Reason: StatusReasonDeactivate, Directive: DirectiveDeactivate})
	})

	t.Run("override ids and duplicate rejection", func(t *testing.T) {
		publicSearch := must(NewServerToolWithID(ServerToolConfig{Config: webSearchServerTool()}, "server:public_search"))
		eq(t, "enabled", newSet(t, false, tsA, publicSearch).Resolve(none).Enabled, []string{"a", "server:public_search"})

		_, err := CreateToolSet[ctxMap](ToolSetConfig{Tools: []Tool{
			webSearch, NewServerTool(ServerToolConfig{Config: webSearchServerTool()}),
		}})
		wantErr(t, err, ErrToolSetDuplicateID, `duplicate tool ID: "server:web_search_2025_08_26"`)
	})

	t.Run("raw type strings and ServerToolConfig.Name are not ids", func(t *testing.T) {
		ts := newSet(t, false, tsA, webSearch)
		_, err := ts.Activate("web_search_2025_08_26")
		wantErr(t, err, ErrToolSetUnknownTool, "unknown tool")
		_, err = ts.Activate("web_search")
		wantErr(t, err, ErrToolSetUnknownTool, "unknown tool")
	})

	t.Run("hand-written server tool without an id", func(t *testing.T) {
		handWritten := struct{ Tool }{NewServerTool(ServerToolConfig{Config: webSearchServerTool()})}
		snap := must(newSet(t, false, tsA, handWritten).Deactivate(wsID)).Resolve(none)
		eq(t, "enabled", snap.Enabled, []string{"a"})
		eq(t, "disabled", snap.Disabled, []string{wsID})
		eq(t, "status", snap.StatusByTool[wsID], ToolStatusEntry{Enabled: false, Reason: StatusReasonDeactivate, Directive: DirectiveDeactivate})
		eq(t, "tools", snap.Tools, []Tool{tsA})
	})

	t.Run("union without discriminator falls back to wire type", func(t *testing.T) {
		raw := components.ResponsesRequestToolUnion{WebSearchServerTool: &components.WebSearchServerTool{
			Type: components.WebSearchServerToolTypeWebSearch20250826,
		}}
		eq(t, "id", ToolSetID(NewServerTool(ServerToolConfig{Config: raw})), wsID)
	})

	t.Run("custom id: real id accepted, synthesized default rejected", func(t *testing.T) {
		erased := must(NewServerToolWithID(ServerToolConfig{Config: webSearchServerTool()}, "server:public_search"))
		snap := must(newSet(t, false, tsA, erased).Deactivate("server:public_search")).Resolve(none)
		eq(t, "enabled", snap.Enabled, []string{"a"})
		eq(t, "disabled", snap.Disabled, []string{"server:public_search"})

		_, err := newSet(t, false, tsA, erased).Deactivate(wsID)
		wantErr(t, err, ErrToolSetUnknownTool, "unknown tool")
	})
}

// ─── defineSituations / resolveSituation ────────────────────────────────────

func TestToolSetSituationsStaticOverlay(t *testing.T) {
	ts := must(must(newSet(t, false, tsA, tsB, tsC).Deactivate("c")).DefineSituations(map[string]SituationConfig[ctxMap]{
		"guest": {Enabled: []string{"a"}, Disabled: []string{"b", "c"}},
		"full":  {Enabled: []string{"a", "b", "c"}},
	}))
	guest := must(ts.ResolveSituation("guest", none))
	eq(t, "tools", guest.Tools, []Tool{tsA})
	eq(t, "activeTools", guest.ActiveTools, []string{"a"})
	eq(t, "enabled", guest.Enabled, []string{"a"})
	eq(t, "disabled", guest.Disabled, []string{"b", "c"})
	eq(t, "status", guest.StatusByTool, map[string]ToolStatusEntry{
		"a": {Enabled: true, Reason: StatusReasonSituation, Directive: DirectiveActivate},
		"b": {Enabled: false, Reason: StatusReasonSituation, Directive: DirectiveDeactivate},
		"c": {Enabled: false, Reason: StatusReasonSituation, Directive: DirectiveDeactivate},
	})
	full := must(ts.ResolveSituation("full", none))
	eq(t, "full", full.Tools, []Tool{tsA, tsB, tsC})

	// The base partition is unaffected by situations.
	eq(t, "base", ts.Resolve(none).Enabled, []string{"a", "b"})
}

func TestToolSetSituationConditionalRules(t *testing.T) {
	ts := must(newSet(t, false, tsA, tsB, tsC).DefineSituations(map[string]SituationConfig[ctxMap]{
		"authed": {
			Enabled:  []string{"a"},
			Disabled: []string{"b"},
			Conditional: map[string]*SituationConditionalRule[ctxMap]{
				"c": SituationActivateWhen(func(in ActivationInput[ctxMap]) bool { return in.Context["admin"] == true }),
			},
		},
	}))
	denied := must(ts.ResolveSituation("authed", ActivationInput[ctxMap]{Context: ctxMap{"admin": false}}))
	eq(t, "tools", denied.Tools, []Tool{tsA})
	eq(t, "enabled", denied.Enabled, []string{"a"})
	eq(t, "disabled", denied.Disabled, []string{"b", "c"})
	eq(t, "status c", denied.StatusByTool["c"], ToolStatusEntry{Enabled: false, Reason: StatusReasonSituation, Directive: DirectiveActivateWhen, Predicate: true})

	allowed := must(ts.ResolveSituation("authed", ActivationInput[ctxMap]{Context: ctxMap{"admin": true}}))
	eq(t, "tools", allowed.Tools, []Tool{tsA, tsC})
	eq(t, "enabled", allowed.Enabled, []string{"a", "c"})

	// Bare rule with empty Mode defaults to activateWhen.
	bare := must(newSet(t, false, tsA).DefineSituations(map[string]SituationConfig[ctxMap]{
		"s": {Conditional: map[string]*SituationConditionalRule[ctxMap]{
			"a": {Predicate: func(ActivationInput[ctxMap]) bool { return false }},
		}},
	}))
	eq(t, "bare default mode", must(bare.ResolveSituation("s", none)).Disabled, []string{"a"})
}

func TestToolSetSituationDeactivateWhen(t *testing.T) {
	ts := must(newSet(t, false, tsA).DefineSituations(map[string]SituationConfig[ctxMap]{
		"guarded": {Conditional: map[string]*SituationConditionalRule[ctxMap]{
			"a": {Mode: ActivationModeDeactivateWhen, Predicate: func(in ActivationInput[ctxMap]) bool { return in.Context["blocked"] == true }},
		}},
	}))
	eq(t, "enabled", must(ts.ResolveSituation("guarded", none)).Enabled, []string{"a"})
	blocked := must(ts.ResolveSituation("guarded", ActivationInput[ctxMap]{Context: ctxMap{"blocked": true}}))
	eq(t, "disabled", blocked.Disabled, []string{"a"})
	eq(t, "status", blocked.StatusByTool["a"], ToolStatusEntry{Enabled: false, Reason: StatusReasonSituation, Directive: DirectiveDeactivateWhen, Predicate: true})

	viaHelper := must(newSet(t, false, tsA).DefineSituations(map[string]SituationConfig[ctxMap]{
		"g": {Conditional: map[string]*SituationConditionalRule[ctxMap]{
			"a": SituationDeactivateWhen(func(ActivationInput[ctxMap]) bool { return true }),
		}},
	}))
	eq(t, "helper", must(viaHelper.ResolveSituation("g", none)).Disabled, []string{"a"})
}

func TestToolSetSituationValidation(t *testing.T) {
	base := newSet(t, false, tsA, tsB)
	yes := func(ActivationInput[ctxMap]) bool { return true }
	cases := []struct {
		name     string
		cfg      SituationConfig[ctxMap]
		sentinel error
		substr   string
	}{
		{"unknown id", SituationConfig[ctxMap]{Enabled: []string{"nope"}}, ErrToolSetUnknownTool, `unknown tool: "nope"`},
		{"enabled+disabled", SituationConfig[ctxMap]{Enabled: []string{"a"}, Disabled: []string{"a"}}, ErrToolSetSituationDuplicate, `lists tool "a" more than once`},
		{"enabled+conditional", SituationConfig[ctxMap]{Enabled: []string{"a"}, Conditional: map[string]*SituationConditionalRule[ctxMap]{"a": SituationActivateWhen(yes)}}, ErrToolSetSituationDuplicate, `lists tool "a" more than once`},
		{"repeated within enabled", SituationConfig[ctxMap]{Enabled: []string{"b", "b"}}, ErrToolSetSituationDuplicate, `lists tool "b" more than once`},
		{"unknown conditional id", SituationConfig[ctxMap]{Conditional: map[string]*SituationConditionalRule[ctxMap]{"nope": SituationActivateWhen(yes)}}, ErrToolSetUnknownTool, `unknown tool: "nope"`},
		{"missing predicate", SituationConfig[ctxMap]{Conditional: map[string]*SituationConditionalRule[ctxMap]{"a": {Mode: ActivationModeActivateWhen}}}, ErrToolSetInvalidConditionalRule, `situation "checkout": conditional rule for tool "a" must be a function or { mode, predicate } object`},
		{"invalid mode", SituationConfig[ctxMap]{Conditional: map[string]*SituationConditionalRule[ctxMap]{"a": {Mode: "sometimes", Predicate: yes}}}, ErrToolSetInvalidConditionalRule, `situation "checkout": conditional rule for tool "a"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := base.DefineSituations(map[string]SituationConfig[ctxMap]{"checkout": tc.cfg})
			wantErr(t, err, tc.sentinel, tc.substr)
		})
	}
}

func TestToolSetSituationIgnoresNilConditionalEntries(t *testing.T) {
	ts := must(newSet(t, false, tsA, tsB).DefineSituations(map[string]SituationConfig[ctxMap]{
		"optional": {Conditional: map[string]*SituationConditionalRule[ctxMap]{
			"a": nil,
			"b": SituationActivateWhen(func(ActivationInput[ctxMap]) bool { return false }),
		}},
	}))
	eq(t, "activeTools", must(ts.ResolveSituation("optional", none)).ActiveTools, []string{"a"})

	// A nil entry does not count toward duplicate detection either.
	_, err := newSet(t, false, tsA).DefineSituations(map[string]SituationConfig[ctxMap]{
		"s": {Enabled: []string{"a"}, Conditional: map[string]*SituationConditionalRule[ctxMap]{"a": nil}},
	})
	if err != nil {
		t.Fatalf("nil conditional entry should be ignored: %v", err)
	}
}

func TestToolSetUnknownSituation(t *testing.T) {
	ts := must(newSet(t, false, tsA).DefineSituations(map[string]SituationConfig[ctxMap]{
		"guest": {Enabled: []string{"a"}},
	}))
	_, err := ts.ResolveSituation("missing", none)
	wantErr(t, err, ErrToolSetUnknownSituation, `unknown situation: "missing"`)
}

func TestToolSetSituationLeavesUnmentionedIDsOnBase(t *testing.T) {
	ts := must(must(newSet(t, false, tsA, tsB, tsC).Deactivate("c")).DefineSituations(map[string]SituationConfig[ctxMap]{
		"onlyB": {Disabled: []string{"b"}},
	}))
	snap := must(ts.ResolveSituation("onlyB", none))
	eq(t, "enabled", snap.Enabled, []string{"a"})
	eq(t, "disabled", snap.Disabled, []string{"b", "c"})
	eq(t, "status c", snap.StatusByTool["c"], ToolStatusEntry{Enabled: false, Reason: StatusReasonDeactivate, Directive: DirectiveDeactivate})
}

func TestToolSetDefineSituationsReplacesAndRespectsMutability(t *testing.T) {
	base := must(newSet(t, false, tsA).DefineSituations(map[string]SituationConfig[ctxMap]{"one": {}}))
	next := must(base.DefineSituations(map[string]SituationConfig[ctxMap]{"two": {}}))
	if next == base {
		t.Fatal("immutable DefineSituations returned receiver")
	}
	if _, err := next.ResolveSituation("one", none); !errors.Is(err, ErrToolSetUnknownSituation) {
		t.Fatalf("situations must be replaced, got %v", err)
	}
	if _, err := base.ResolveSituation("one", none); err != nil {
		t.Fatalf("original situations must be untouched: %v", err)
	}
	// Directives made after DefineSituations keep the situations.
	after := must(next.Deactivate("a"))
	if _, err := after.ResolveSituation("two", none); err != nil {
		t.Fatalf("situations lost across mutation: %v", err)
	}

	mut := newSet(t, true, tsA)
	if r := must(mut.DefineSituations(map[string]SituationConfig[ctxMap]{"x": {Disabled: []string{"a"}}})); r != mut {
		t.Fatal("mutable DefineSituations must return receiver")
	}
	eq(t, "mutable", must(mut.ResolveSituation("x", none)).Disabled, []string{"a"})
	// A clone gets an independent situation registry.
	clone := mut.Clone()
	must(mut.DefineSituations(map[string]SituationConfig[ctxMap]{}))
	if _, err := clone.ResolveSituation("x", none); err != nil {
		t.Fatalf("clone situations should be independent: %v", err)
	}
}

// ─── TShared generic ────────────────────────────────────────────────────────

type appContext struct {
	IsAuthenticated bool
	UserID          string
}

func TestToolSetTypedSharedContext(t *testing.T) {
	ts, err := CreateToolSet[*appContext](ToolSetConfig{Tools: []Tool{tsA}})
	if err != nil {
		t.Fatal(err)
	}
	ts = must(ts.ActivateWhen("a", func(in ActivationInput[*appContext]) bool {
		if in.Context == nil {
			return false
		}
		return in.Context.IsAuthenticated
	}))
	eq(t, "authed", ts.Resolve(ActivationInput[*appContext]{Context: &appContext{IsAuthenticated: true, UserID: "u1"}}).ActiveTools, []string{"a"})
	eq(t, "anon", ts.Resolve(ActivationInput[*appContext]{Context: &appContext{UserID: "u1"}}).ActiveTools, []string{})
	eq(t, "absent", ts.Resolve(ActivationInput[*appContext]{}).ActiveTools, []string{})
}

// ─── callModel-oriented shape ───────────────────────────────────────────────

func TestToolSetCallModelShape(t *testing.T) {
	snap := must(newSet(t, false, tsA, tsB, tsC).Deactivate("b")).Resolve(none)
	eq(t, "callModel.tools", snap.CallModel.Tools, []Tool{tsA, tsC})
	eq(t, "callModel.activeTools", snap.CallModel.ActiveTools, []string{"a", "c"})

	// The snapshot's CallModel field does not alias the top-level slices.
	snap.CallModel.ActiveTools[0] = "mutated"
	eq(t, "top-level untouched", snap.ActiveTools, []string{"a", "c"})
}

// When every client tool is deactivated, ActiveTools must be an empty
// non-nil slice: CallModel treats nil as "no filter" but empty as "filter
// every client tool out" — the latter is what upstream's [] means.
func TestToolSetAllClientToolsDeactivatedStillFilters(t *testing.T) {
	webSearch := NewServerTool(ServerToolConfig{Config: webSearchServerTool()})
	snap := must(newSet(t, false, tsA, webSearch, tsB).Deactivate("a", "b")).Resolve(none)
	if snap.CallModel.ActiveTools == nil {
		t.Fatal("ActiveTools must be non-nil when all client tools are off")
	}
	// Feeding the full tool list plus the snapshot's ActiveTools through the
	// engine filter yields exactly the snapshot's active tools.
	eq(t, "filtered", filterToolsByActiveNames([]Tool{tsA, webSearch, tsB}, snap.CallModel.ActiveTools), []Tool{webSearch})

	snapAllOff := must(newSet(t, false, tsA, tsB).Deactivate("a", "b")).Resolve(none)
	if got := filterToolsByActiveNames(snapAllOff.CallModel.Tools, snapAllOff.CallModel.ActiveTools); got != nil {
		t.Fatalf("fully deactivated set must collapse to nil tools, got %v", got)
	}
}

// ─── concurrency ────────────────────────────────────────────────────────────

func TestToolSetMutableConcurrentUse(t *testing.T) {
	ts := newSet(t, true, tsA, tsB, tsC)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _ = ts.Deactivate("a")
		}()
		go func() {
			defer wg.Done()
			_, _ = ts.Activate("a")
			_, _ = ts.DefineSituations(map[string]SituationConfig[ctxMap]{"s": {Disabled: []string{"b"}}})
		}()
		go func() {
			defer wg.Done()
			snap := ts.Resolve(none)
			if len(snap.StatusByTool) != 3 {
				t.Errorf("statusByTool not exhaustive: %v", snap.StatusByTool)
			}
			_ = ts.Clone().Resolve(none)
		}()
	}
	wg.Wait()
	enabled := ts.Resolve(none).Enabled
	eq(t, "b,c active", enabled[len(enabled)-2:], []string{"b", "c"})
}

// A predicate may mutate a mutable set it belongs to without deadlocking.
// As upstream (which reads the live activation map per tool), the mutation
// is visible to tools evaluated later in the same Resolve.
func TestToolSetPredicateMayMutateMutableSet(t *testing.T) {
	ts := newSet(t, true, tsA, tsB)
	must(ts.ActivateWhen("a", func(ActivationInput[ctxMap]) bool {
		_, _ = ts.Deactivate("b")
		return true
	}))
	eq(t, "enabled", ts.Resolve(none).Enabled, []string{"a"})
}
