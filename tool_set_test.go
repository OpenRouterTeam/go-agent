package agent

// Ports the runtime cases of upstream tests/unit/tool-set.test.ts, plus cases
// for what only exists in Go: predicate errors, Apply and concurrent use.

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

func toolSetTool(name string) Tool {
	return MustNewTool(ToolConfig[struct{}]{
		Name:        name,
		Description: name + " tool",
		Execute: func(context.Context, struct{}, ToolExecuteContext) (any, error) {
			return map[string]any{"name": name}, nil
		},
	})
}

func newToolSet(t *testing.T, tools ...Tool) *ToolSet {
	t.Helper()
	return okSet(t)(CreateToolSet(ToolSetOptions{Tools: tools}))
}

func newMutableToolSet(t *testing.T, tools ...Tool) *ToolSet {
	t.Helper()
	return okSet(t)(CreateToolSet(ToolSetOptions{Tools: tools, Mutable: true}))
}

// okSet unwraps a (*ToolSet, error) result, failing the test on error.
func okSet(t *testing.T) func(*ToolSet, error) *ToolSet {
	return func(ts *ToolSet, err error) *ToolSet {
		t.Helper()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return ts
	}
}

func okSnapshot(t *testing.T) func(*ResolvedToolSnapshot, error) *ResolvedToolSnapshot {
	return func(s *ResolvedToolSnapshot, err error) *ResolvedToolSnapshot {
		t.Helper()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return s
	}
}

func resolveSet(t *testing.T, ts *ToolSet, sharedContext map[string]any) *ResolvedToolSnapshot {
	t.Helper()
	return okSnapshot(t)(ts.Resolve(context.Background(), ToolSetPredicateInput{Context: sharedContext}))
}

func resolveSituation(t *testing.T, ts *ToolSet, name string, sharedContext map[string]any) *ResolvedToolSnapshot {
	t.Helper()
	return okSnapshot(t)(ts.ResolveSituation(context.Background(), name, ToolSetPredicateInput{Context: sharedContext}))
}

func toolIDs(tools []Tool) []string {
	ids := []string{}
	for _, tool := range tools {
		ids = append(ids, ToolID(tool))
	}
	return ids
}

// wantIDs compares exactly, so a nil slice does not pass for an empty one.
func wantIDs(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", what, got, want)
	}
}

func wantStatus(t *testing.T, s *ResolvedToolSnapshot, want map[string]ToolStatusEntry) {
	t.Helper()
	if !reflect.DeepEqual(s.StatusByTool, want) {
		t.Errorf("StatusByTool = %+v, want %+v", s.StatusByTool, want)
	}
}

func wantSetError(t *testing.T, ts *ToolSet, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want it to contain %q", err, want)
	}
	if ts != nil {
		t.Error("a failed call must return a nil set")
	}
}

func always(v bool) ToolSetPredicate {
	return func(context.Context, ToolSetPredicateInput) (bool, error) { return v, nil }
}

func contextFlag(key string) ToolSetPredicate {
	return func(_ context.Context, in ToolSetPredicateInput) (bool, error) { return in.Context[key] == true, nil }
}

var statusDefault = ToolStatusEntry{Enabled: true, Reason: ToolStatusReasonDefault}

func TestCreateToolSet(t *testing.T) {
	a, b, c := toolSetTool("a"), toolSetTool("b"), toolSetTool("c")

	t.Run("preserves tool order", func(t *testing.T) {
		wantIDs(t, "Tools", toolIDs(newToolSet(t, a, b, c).Tools()), "a", "b", "c")
	})
	t.Run("rejects duplicate tool names", func(t *testing.T) {
		ts, err := CreateToolSet(ToolSetOptions{Tools: []Tool{a, toolSetTool("a")}})
		wantSetError(t, ts, err, `Duplicate tool ID: "a"`)
	})
	t.Run("rejects nil tools", func(t *testing.T) {
		ts, err := CreateToolSet(ToolSetOptions{Tools: []Tool{a, nil}})
		wantSetError(t, ts, err, "tool at index 1 is nil")
	})
	t.Run("constructs an empty set", func(t *testing.T) {
		ts := newToolSet(t)
		wantIDs(t, "Tools", toolIDs(ts.Tools()))
		s := resolveSet(t, ts, nil)
		if s.Tools == nil || len(s.Tools) != 0 {
			t.Errorf("Tools = %#v, want empty non-nil", s.Tools)
		}
		wantIDs(t, "ActiveTools", s.ActiveTools)
		wantIDs(t, "Enabled", s.Enabled)
		wantIDs(t, "Disabled", s.Disabled)
		wantStatus(t, s, map[string]ToolStatusEntry{})
	})
	t.Run("defaults all tools to active", func(t *testing.T) {
		s := resolveSet(t, newToolSet(t, a, b), nil)
		if !reflect.DeepEqual(s.Tools, []Tool{a, b}) {
			t.Errorf("Tools = %v", toolIDs(s.Tools))
		}
		wantIDs(t, "ActiveTools", s.ActiveTools, "a", "b")
		wantIDs(t, "Enabled", s.Enabled, "a", "b")
		wantIDs(t, "Disabled", s.Disabled)
		wantStatus(t, s, map[string]ToolStatusEntry{"a": statusDefault, "b": statusDefault})
	})
	t.Run("is isolated from caller slices", func(t *testing.T) {
		in := []Tool{a, b}
		ts := newToolSet(t, in...)
		in[0] = c
		ts.Tools()[1] = c
		wantIDs(t, "Tools", toolIDs(ts.Tools()), "a", "b")
		wantIDs(t, "resolved", toolIDs(resolveSet(t, ts, nil).Tools), "a", "b")
	})
}

func TestToolSetActivateDeactivate(t *testing.T) {
	a, b, c := toolSetTool("a"), toolSetTool("b"), toolSetTool("c")

	t.Run("deactivates a single tool", func(t *testing.T) {
		s := resolveSet(t, okSet(t)(newToolSet(t, a, b, c).Deactivate("b")), nil)
		wantIDs(t, "ActiveTools", s.ActiveTools, "a", "c")
		wantIDs(t, "Disabled", s.Disabled, "b")
		wantIDs(t, "Tools", toolIDs(s.Tools), "a", "c")
	})
	t.Run("accepts several names", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b, c).Deactivate("a", "b"))
		ts = okSet(t)(ts.Activate("b"))
		wantIDs(t, "ActiveTools", resolveSet(t, ts, nil).ActiveTools, "b", "c")
	})
	for _, mutable := range []bool{false, true} {
		t.Run("rejects unknown names without changing the set", func(t *testing.T) {
			ts := okSet(t)(CreateToolSet(ToolSetOptions{Tools: []Tool{a}, Mutable: mutable}))
			got, err := ts.Activate("missing")
			wantSetError(t, got, err, `Unknown tool: "missing"`)
			got, err = ts.Deactivate("a", "missing")
			wantSetError(t, got, err, `Unknown tool: "missing"`)
			wantIDs(t, "ActiveTools", resolveSet(t, ts, nil).ActiveTools, "a")
		})
	}
}

func TestToolSetConditional(t *testing.T) {
	a, b := toolSetTool("a"), toolSetTool("b")

	t.Run("activateWhen defaults to inactive", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).ActivateWhen("a", contextFlag("enabled")))
		wantIDs(t, "without context", resolveSet(t, ts, nil).ActiveTools, "b")
		wantIDs(t, "with context", resolveSet(t, ts, map[string]any{"enabled": true}).ActiveTools, "a", "b")
	})
	t.Run("activateWhen accepts a map", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).ActivateWhenMap(map[string]ToolSetPredicate{"a": always(true), "b": always(false)}))
		wantIDs(t, "ActiveTools", resolveSet(t, ts, nil).ActiveTools, "a")
	})
	t.Run("deactivateWhen defaults to active", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).DeactivateWhen("a", contextFlag("blocked")))
		wantIDs(t, "predicate false", resolveSet(t, ts, nil).ActiveTools, "a", "b")
		wantIDs(t, "predicate true", resolveSet(t, ts, map[string]any{"blocked": true}).ActiveTools, "b")
	})
	t.Run("deactivateWhen accepts a map", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).DeactivateWhenMap(map[string]ToolSetPredicate{"a": always(true), "b": always(false)}))
		wantIDs(t, "ActiveTools", resolveSet(t, ts, nil).ActiveTools, "b")
	})
	t.Run("ignores nil map entries", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).ActivateWhenMap(map[string]ToolSetPredicate{"a": nil, "b": always(false)}))
		wantIDs(t, "ActiveTools", resolveSet(t, ts, nil).ActiveTools, "a")
	})

	type single func(*ToolSet, string, ToolSetPredicate) (*ToolSet, error)
	type multi func(*ToolSet, map[string]ToolSetPredicate) (*ToolSet, error)
	for name, m := range map[string]struct {
		single single
		multi  multi
	}{
		"activateWhen":   {(*ToolSet).ActivateWhen, (*ToolSet).ActivateWhenMap},
		"deactivateWhen": {(*ToolSet).DeactivateWhen, (*ToolSet).DeactivateWhenMap},
	} {
		t.Run(name+" validates before applying", func(t *testing.T) {
			ts := newMutableToolSet(t, a, b)
			got, err := m.multi(ts, map[string]ToolSetPredicate{"a": always(true), "nope": always(true)})
			wantSetError(t, got, err, `Unknown tool: "nope"`)
			got, err = m.single(ts, "nope", always(true))
			wantSetError(t, got, err, `Unknown tool: "nope"`)
			got, err = m.single(ts, "a", nil)
			wantSetError(t, got, err, "activateWhen/deactivateWhen requires a predicate when called with a name")
			got, err = m.multi(ts, nil)
			wantSetError(t, got, err, "activateWhen/deactivateWhen requires a name+predicate or predicate map")
			wantStatus(t, resolveSet(t, ts, nil), map[string]ToolStatusEntry{"a": statusDefault, "b": statusDefault})
		})
	}

	t.Run("a false predicate lists the tool as disabled", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).Deactivate("b"))
		ts = okSet(t)(ts.ActivateWhen("a", always(false)))
		wantIDs(t, "Disabled", resolveSet(t, ts, nil).Disabled, "a", "b")
	})
	t.Run("last directive wins", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).Activate("a"))
		ts = okSet(t)(ts.DeactivateWhen("a", always(true)))
		wantIDs(t, "conditional last", resolveSet(t, ts, nil).ActiveTools, "b")

		ts = okSet(t)(newToolSet(t, a, b).DeactivateWhen("a", always(true)))
		ts = okSet(t)(ts.Activate("a"))
		wantIDs(t, "static last", resolveSet(t, ts, nil).ActiveTools, "a", "b")
	})
	t.Run("predicate errors abort resolution", func(t *testing.T) {
		boom := errors.New("boom")
		fail := func(context.Context, ToolSetPredicateInput) (bool, error) { return true, boom }
		ts := okSet(t)(newToolSet(t, a, b).ActivateWhen("b", fail))
		ts = okSet(t)(ts.DefineSituations(map[string]SituationConfig{"s": {Enabled: []string{"a"}}}))
		for name, resolve := range map[string]func() (*ResolvedToolSnapshot, error){
			"Resolve": func() (*ResolvedToolSnapshot, error) {
				return ts.Resolve(context.Background(), ToolSetPredicateInput{})
			},
			"InferTools": func() (*ResolvedToolSnapshot, error) {
				return ts.InferTools(context.Background(), ToolSetPredicateInput{})
			},
			"ResolveSituation": func() (*ResolvedToolSnapshot, error) {
				return ts.ResolveSituation(context.Background(), "s", ToolSetPredicateInput{})
			},
		} {
			s, err := resolve()
			if s != nil || !errors.Is(err, boom) || !strings.Contains(err.Error(), `"b"`) {
				t.Errorf("%s = %v, %v; want nil and an error wrapping boom that names the tool", name, s, err)
			}
		}
	})
}

func TestToolSetMutability(t *testing.T) {
	a, b, c := toolSetTool("a"), toolSetTool("b"), toolSetTool("c")
	mutators := map[string]func(*ToolSet) (*ToolSet, error){
		"Activate":       func(ts *ToolSet) (*ToolSet, error) { return ts.Activate("a") },
		"Deactivate":     func(ts *ToolSet) (*ToolSet, error) { return ts.Deactivate("b") },
		"ActivateWhen":   func(ts *ToolSet) (*ToolSet, error) { return ts.ActivateWhen("c", always(true)) },
		"DeactivateWhen": func(ts *ToolSet) (*ToolSet, error) { return ts.DeactivateWhen("c", always(false)) },
		"DefineSituations": func(ts *ToolSet) (*ToolSet, error) {
			return ts.DefineSituations(map[string]SituationConfig{"s": {Disabled: []string{"a"}}})
		},
	}
	for name, mutate := range mutators {
		t.Run(name, func(t *testing.T) {
			immutable := newToolSet(t, a, b, c)
			if okSet(t)(mutate(immutable)) == immutable {
				t.Error("an immutable set must return a new instance")
			}
			wantStatus(t, resolveSet(t, immutable, nil), map[string]ToolStatusEntry{"a": statusDefault, "b": statusDefault, "c": statusDefault})
			if _, err := immutable.ResolveSituation(context.Background(), "s", ToolSetPredicateInput{}); err == nil {
				t.Error("the original must not gain the situation")
			}

			mutable := newMutableToolSet(t, a, b, c)
			if okSet(t)(mutate(mutable)) != mutable {
				t.Error("a mutable set must return itself")
			}
		})
	}
	t.Run("immutable result carries the change", func(t *testing.T) {
		base := newToolSet(t, a, b)
		next := okSet(t)(base.Deactivate("a"))
		wantIDs(t, "base", resolveSet(t, base, nil).ActiveTools, "a", "b")
		wantIDs(t, "next", resolveSet(t, next, nil).ActiveTools, "b")
	})
	t.Run("mutable aliases observe the change", func(t *testing.T) {
		base := newMutableToolSet(t, a, b)
		alias := base
		okSet(t)(base.Deactivate("a"))
		wantIDs(t, "alias", resolveSet(t, alias, nil).ActiveTools, "b")
	})
}

func TestToolSetClone(t *testing.T) {
	a, b := toolSetTool("a"), toolSetTool("b")

	t.Run("copies state and can flip to mutable", func(t *testing.T) {
		immutable := okSet(t)(newToolSet(t, a, b).Deactivate("a"))
		clone := immutable.CloneWithMutability(true)
		wantIDs(t, "clone before", resolveSet(t, clone, nil).ActiveTools, "b")
		okSet(t)(clone.Activate("a"))
		wantIDs(t, "clone after", resolveSet(t, clone, nil).ActiveTools, "a", "b")
		wantIDs(t, "original", resolveSet(t, immutable, nil).ActiveTools, "b")
	})
	t.Run("can flip to immutable", func(t *testing.T) {
		clone := newMutableToolSet(t, a).CloneWithMutability(false)
		if okSet(t)(clone.Deactivate("a")) == clone {
			t.Error("clone should be immutable")
		}
		wantIDs(t, "clone", resolveSet(t, clone, nil).ActiveTools, "a")
	})
	t.Run("inherits mutability", func(t *testing.T) {
		mutable := newMutableToolSet(t, a)
		clone := mutable.Clone()
		if clone == mutable {
			t.Fatal("Clone must return a new instance")
		}
		if okSet(t)(clone.Deactivate("a")) != clone {
			t.Error("clone of a mutable set should be mutable")
		}
		wantIDs(t, "original", resolveSet(t, mutable, nil).ActiveTools, "a")

		immutable := newToolSet(t, a).Clone()
		if okSet(t)(immutable.Deactivate("a")) == immutable {
			t.Error("clone of an immutable set should be immutable")
		}
	})
	t.Run("copies situations independently", func(t *testing.T) {
		original := newMutableToolSet(t, a, b)
		okSet(t)(original.DefineSituations(map[string]SituationConfig{"s": {Disabled: []string{"a"}}}))
		clone := original.Clone()
		okSet(t)(original.DefineSituations(nil))
		wantIDs(t, "clone", resolveSituation(t, clone, "s", nil).ActiveTools, "b")
		if _, err := original.ResolveSituation(context.Background(), "s", ToolSetPredicateInput{}); err == nil {
			t.Error("redefinition should have cleared the original's situations")
		}
	})
}

func TestToolSetPredicateInput(t *testing.T) {
	a, b := toolSetTool("a"), toolSetTool("b")

	t.Run("fields are nil when omitted", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a).ActivateWhen("a", func(_ context.Context, in ToolSetPredicateInput) (bool, error) {
			return in.State == nil && in.Context == nil, nil
		}))
		wantIDs(t, "ActiveTools", resolveSet(t, ts, nil).ActiveTools, "a")
	})
	t.Run("passes context.Context, state and shared context through", func(t *testing.T) {
		type key struct{}
		ctx := context.WithValue(context.Background(), key{}, "marker")
		state := CreateInitialState()
		want := ToolSetPredicateInput{State: &state, Context: map[string]any{"foo": "bar"}}
		calls := 0
		ts := okSet(t)(newToolSet(t, a).ActivateWhen("a", func(got context.Context, in ToolSetPredicateInput) (bool, error) {
			calls++
			if got.Value(key{}) != "marker" || in.State != want.State || !reflect.DeepEqual(in.Context, want.Context) {
				t.Errorf("predicate got %v, %+v", got, in)
			}
			return true, nil
		}))
		okSnapshot(t)(ts.Resolve(ctx, want))
		if calls != 1 {
			t.Errorf("predicate ran %d times, want 1", calls)
		}
	})
	t.Run("InferTools matches Resolve", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, a, b).Deactivate("a"))
		inferred := okSnapshot(t)(ts.InferTools(context.Background(), ToolSetPredicateInput{}))
		if resolved := resolveSet(t, ts, nil); !reflect.DeepEqual(inferred, resolved) {
			t.Errorf("InferTools = %+v, Resolve = %+v", inferred, resolved)
		}
	})
}

func TestToolSetStatusByTool(t *testing.T) {
	t.Run("covers every ID with metadata", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, toolSetTool("a"), toolSetTool("b"), toolSetTool("c"), toolSetTool("d"), toolSetTool("e")).Deactivate("b"))
		ts = okSet(t)(ts.ActivateWhen("c", always(true)))
		ts = okSet(t)(ts.Activate("d"))
		ts = okSet(t)(ts.DeactivateWhen("e", always(true)))
		s := resolveSet(t, ts, nil)
		wantStatus(t, s, map[string]ToolStatusEntry{
			"a": statusDefault,
			"b": {Reason: ToolStatusReasonDeactivate, Directive: ToolDirectiveDeactivate},
			"c": {Enabled: true, Reason: ToolStatusReasonActivateWhen, Directive: ToolDirectiveActivateWhen, Predicate: true},
			"d": {Enabled: true, Reason: ToolStatusReasonActivate, Directive: ToolDirectiveActivate},
			"e": {Reason: ToolStatusReasonDeactivateWhen, Directive: ToolDirectiveDeactivateWhen, Predicate: true},
		})
		wantIDs(t, "Enabled", s.Enabled, "a", "c", "d")
		wantIDs(t, "Disabled", s.Disabled, "b", "e")
	})
	t.Run("serializes like upstream", func(t *testing.T) {
		ts := okSet(t)(newToolSet(t, toolSetTool("a"), toolSetTool("b")).ActivateWhen("b", always(false)))
		got, err := json.Marshal(resolveSet(t, ts, nil).StatusByTool)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"a":{"enabled":true,"reason":"default"},"b":{"enabled":false,"reason":"activateWhen","directive":"activateWhen","predicate":true}}`
		if string(got) != want {
			t.Errorf("JSON = %s, want %s", got, want)
		}
	})
	t.Run("treats JS prototype names as ordinary IDs", func(t *testing.T) {
		ts := newToolSet(t, toolSetTool("a"), toolSetTool("__proto__"), toolSetTool("constructor"), toolSetTool("prototype"), toolSetTool("b"))
		s := resolveSet(t, okSet(t)(ts.Deactivate("constructor")), nil)
		wantStatus(t, s, map[string]ToolStatusEntry{
			"a": statusDefault, "b": statusDefault, "__proto__": statusDefault, "prototype": statusDefault,
			"constructor": {Reason: ToolStatusReasonDeactivate, Directive: ToolDirectiveDeactivate},
		})
		wantIDs(t, "Enabled", s.Enabled, "a", "__proto__", "prototype", "b")
		wantIDs(t, "ActiveTools", s.ActiveTools, "a", "__proto__", "prototype", "b")
		wantIDs(t, "Tools", toolIDs(s.Tools), "a", "__proto__", "prototype", "b")
		wantIDs(t, "Disabled", s.Disabled, "constructor")
	})
}

// handWrittenServerTool is a server tool not built by NewServerTool.
type handWrittenServerTool struct{ Tool }

func TestToolSetServerTools(t *testing.T) {
	const searchID = "server:web_search_2025_08_26"
	a, b := toolSetTool("a"), toolSetTool("b")
	search := NewServerTool(ServerToolConfig{Config: webSearchServerTool()})
	datetime := NewServerTool(ServerToolConfig{
		Config: components.CreateResponsesRequestToolUnionOpenrouterDatetime(components.DatetimeServerTool{}),
	})
	public := NewServerTool(ServerToolConfig{ID: "server:public_search", Config: webSearchServerTool()})

	t.Run("keeps construction order and default IDs", func(t *testing.T) {
		wantIDs(t, "Tools", toolIDs(newToolSet(t, a, search, b, datetime).Tools()), "a", searchID, "b", "server:openrouter:datetime")
	})
	t.Run("active server tools are not in ActiveTools", func(t *testing.T) {
		s := resolveSet(t, okSet(t)(newToolSet(t, a, search, b).Deactivate("a")), nil)
		wantIDs(t, "Tools", toolIDs(s.Tools), searchID, "b")
		wantIDs(t, "ActiveTools", s.ActiveTools, "b")
		wantIDs(t, "Enabled", s.Enabled, searchID, "b")
		if s.StatusByTool[searchID] != statusDefault {
			t.Errorf("status = %+v", s.StatusByTool[searchID])
		}
	})
	for name, tool := range map[string]Tool{"built": search, "hand-written": handWrittenServerTool{search}} {
		t.Run("deactivates a "+name+" server tool by stable ID", func(t *testing.T) {
			s := resolveSet(t, okSet(t)(newToolSet(t, a, tool, b).Deactivate(searchID)), nil)
			wantIDs(t, "Tools", toolIDs(s.Tools), "a", "b")
			wantIDs(t, "Enabled", s.Enabled, "a", "b")
			wantIDs(t, "Disabled", s.Disabled, searchID)
			want := ToolStatusEntry{Reason: ToolStatusReasonDeactivate, Directive: ToolDirectiveDeactivate}
			if s.StatusByTool[searchID] != want {
				t.Errorf("status = %+v, want %+v", s.StatusByTool[searchID], want)
			}
		})
	}
	t.Run("custom IDs replace the default", func(t *testing.T) {
		wantIDs(t, "Enabled", resolveSet(t, newToolSet(t, a, public, search), nil).Enabled, "a", "server:public_search", searchID)

		ts := newToolSet(t, a, public)
		s := resolveSet(t, okSet(t)(ts.Deactivate("server:public_search")), nil)
		wantIDs(t, "Enabled", s.Enabled, "a")
		wantIDs(t, "Disabled", s.Disabled, "server:public_search")

		got, err := ts.Deactivate(searchID)
		wantSetError(t, got, err, "Unknown tool")
	})
	t.Run("rejects duplicate server IDs", func(t *testing.T) {
		ts, err := CreateToolSet(ToolSetOptions{Tools: []Tool{search, NewServerTool(ServerToolConfig{Config: webSearchServerTool()})}})
		wantSetError(t, ts, err, `Duplicate tool ID: "`+searchID+`"`)
	})
	t.Run("rejects the raw type string", func(t *testing.T) {
		ts, err := newToolSet(t, a, search).Activate("web_search_2025_08_26")
		wantSetError(t, ts, err, "Unknown tool")
	})
}

func TestToolSetSituations(t *testing.T) {
	a, b, c := toolSetTool("a"), toolSetTool("b"), toolSetTool("c")
	define := func(t *testing.T, ts *ToolSet, s map[string]SituationConfig) *ToolSet {
		t.Helper()
		return okSet(t)(ts.DefineSituations(s))
	}

	t.Run("overlays static states", func(t *testing.T) {
		ts := define(t, okSet(t)(newToolSet(t, a, b, c).Deactivate("c")), map[string]SituationConfig{
			"guest": {Enabled: []string{"a"}, Disabled: []string{"b", "c"}},
			"full":  {Enabled: []string{"a", "b", "c"}},
		})
		guest := resolveSituation(t, ts, "guest", nil)
		wantIDs(t, "guest Tools", toolIDs(guest.Tools), "a")
		wantIDs(t, "guest ActiveTools", guest.ActiveTools, "a")
		wantIDs(t, "guest Enabled", guest.Enabled, "a")
		wantIDs(t, "guest Disabled", guest.Disabled, "b", "c")
		off := ToolStatusEntry{Reason: ToolStatusReasonSituation, Directive: ToolDirectiveDeactivate}
		wantStatus(t, guest, map[string]ToolStatusEntry{
			"a": {Enabled: true, Reason: ToolStatusReasonSituation, Directive: ToolDirectiveActivate}, "b": off, "c": off,
		})
		wantIDs(t, "full Tools", toolIDs(resolveSituation(t, ts, "full", nil).Tools), "a", "b", "c")
		// Resolving a situation must not leak into the base set.
		wantIDs(t, "base", resolveSet(t, ts, nil).ActiveTools, "a", "b")
	})
	t.Run("conditional rules default to activateWhen", func(t *testing.T) {
		ts := define(t, newToolSet(t, a, b, c), map[string]SituationConfig{"authed": {
			Enabled: []string{"a"}, Disabled: []string{"b"},
			Conditional: map[string]*SituationConditionalRule{"c": {Predicate: contextFlag("admin")}},
		}})
		denied := resolveSituation(t, ts, "authed", map[string]any{"admin": false})
		wantIDs(t, "denied Tools", toolIDs(denied.Tools), "a")
		wantIDs(t, "denied Disabled", denied.Disabled, "b", "c")
		want := ToolStatusEntry{Reason: ToolStatusReasonSituation, Directive: ToolDirectiveActivateWhen, Predicate: true}
		if denied.StatusByTool["c"] != want {
			t.Errorf("status = %+v, want %+v", denied.StatusByTool["c"], want)
		}
		wantIDs(t, "allowed", resolveSituation(t, ts, "authed", map[string]any{"admin": true}).Enabled, "a", "c")
	})
	t.Run("supports deactivateWhen rules", func(t *testing.T) {
		ts := define(t, newToolSet(t, a), map[string]SituationConfig{"guarded": {
			Conditional: map[string]*SituationConditionalRule{"a": {Mode: ToolDirectiveDeactivateWhen, Predicate: contextFlag("blocked")}},
		}})
		wantIDs(t, "open", resolveSituation(t, ts, "guarded", nil).Enabled, "a")
		blocked := resolveSituation(t, ts, "guarded", map[string]any{"blocked": true})
		wantIDs(t, "blocked", blocked.Disabled, "a")
		wantStatus(t, blocked, map[string]ToolStatusEntry{
			"a": {Reason: ToolStatusReasonSituation, Directive: ToolDirectiveDeactivateWhen, Predicate: true},
		})
	})
	t.Run("ignores nil conditional rules", func(t *testing.T) {
		ts := define(t, newToolSet(t, a, b), map[string]SituationConfig{"optional": {
			Conditional: map[string]*SituationConditionalRule{"a": nil, "b": {Predicate: always(false)}},
		}})
		wantIDs(t, "ActiveTools", resolveSituation(t, ts, "optional", nil).ActiveTools, "a")
	})

	const malformed = `Situation "bad": conditional rule for tool "a" must be a function or { mode, predicate } object`
	for name, tc := range map[string]struct {
		config SituationConfig
		want   string
	}{
		"unknown enabled":     {SituationConfig{Enabled: []string{"nope"}}, `Unknown tool: "nope"`},
		"unknown disabled":    {SituationConfig{Disabled: []string{"nope"}}, `Unknown tool: "nope"`},
		"unknown conditional": {SituationConfig{Conditional: map[string]*SituationConditionalRule{"nope": {Predicate: always(true)}}}, `Unknown tool: "nope"`},
		"repeated":            {SituationConfig{Enabled: []string{"a", "a"}}, `Situation "bad" lists tool "a" more than once`},
		"enabled+disabled":    {SituationConfig{Enabled: []string{"a"}, Disabled: []string{"a"}}, `lists tool "a" more than once`},
		"enabled+conditional": {SituationConfig{Enabled: []string{"a"}, Conditional: map[string]*SituationConditionalRule{"a": {Predicate: always(true)}}}, `lists tool "a" more than once`},
		"missing predicate":   {SituationConfig{Conditional: map[string]*SituationConditionalRule{"a": {Mode: ToolDirectiveActivateWhen}}}, malformed},
		"invalid mode":        {SituationConfig{Conditional: map[string]*SituationConditionalRule{"a": {Mode: "sometimes", Predicate: always(true)}}}, malformed},
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			ts := newMutableToolSet(t, a, b)
			got, err := ts.DefineSituations(map[string]SituationConfig{"bad": tc.config})
			wantSetError(t, got, err, tc.want)
			if _, err := ts.ResolveSituation(context.Background(), "bad", ToolSetPredicateInput{}); err == nil {
				t.Error("a rejected situation must not be registered")
			}
		})
	}

	t.Run("rejects unknown situations", func(t *testing.T) {
		ts := define(t, newToolSet(t, a), map[string]SituationConfig{"guest": {Enabled: []string{"a"}}})
		s, err := ts.ResolveSituation(context.Background(), "missing", ToolSetPredicateInput{})
		if s != nil || err == nil || err.Error() != `Unknown situation: "missing"` {
			t.Errorf("got %v, %v", s, err)
		}
	})
	t.Run("redefining replaces earlier situations", func(t *testing.T) {
		ts := define(t, newToolSet(t, a), map[string]SituationConfig{"old": {}})
		ts = define(t, ts, map[string]SituationConfig{"new": {}})
		if _, err := ts.ResolveSituation(context.Background(), "old", ToolSetPredicateInput{}); err == nil {
			t.Error("old situation should be gone")
		}
		wantIDs(t, "new", resolveSituation(t, ts, "new", nil).ActiveTools, "a")
	})
	t.Run("unmentioned tools keep their base state", func(t *testing.T) {
		ts := define(t, okSet(t)(newToolSet(t, a, b, c).Deactivate("c")), map[string]SituationConfig{"onlyB": {Disabled: []string{"b"}}})
		s := resolveSituation(t, ts, "onlyB", nil)
		wantIDs(t, "Enabled", s.Enabled, "a")
		wantIDs(t, "Disabled", s.Disabled, "b", "c")
		if s.StatusByTool["c"].Reason != ToolStatusReasonDeactivate {
			t.Errorf("c reason = %q, want the base directive", s.StatusByTool["c"].Reason)
		}
	})
	t.Run("later directives keep situations", func(t *testing.T) {
		ts := define(t, newToolSet(t, a, b), map[string]SituationConfig{"s": {Enabled: []string{"a"}}})
		ts = okSet(t)(ts.Deactivate("a", "b"))
		wantIDs(t, "ActiveTools", resolveSituation(t, ts, "s", nil).ActiveTools, "a")
	})
}

func TestResolvedToolSnapshotApply(t *testing.T) {
	a, b, c := toolSetTool("a"), toolSetTool("b"), toolSetTool("c")

	t.Run("replaces only Tools and ActiveTools", func(t *testing.T) {
		s := resolveSet(t, okSet(t)(newToolSet(t, a, b, c).Deactivate("b")), nil)
		in := CallModelInput{Model: "m", Input: "hi", Tools: []Tool{b}, ActiveTools: []string{"b"}}
		out := s.Apply(in)
		if out.Model != "m" || out.Input != "hi" {
			t.Errorf("Apply changed unrelated fields: %+v", out)
		}
		wantIDs(t, "Tools", toolIDs(out.Tools), "a", "c")
		wantIDs(t, "ActiveTools", out.ActiveTools, "a", "c")
		wantIDs(t, "input ActiveTools", in.ActiveTools, "b")

		out.Tools[0], out.ActiveTools[0] = b, "b"
		wantIDs(t, "snapshot Tools", toolIDs(s.Tools), "a", "c")
		wantIDs(t, "snapshot ActiveTools", s.ActiveTools, "a", "c")
	})
	t.Run("no active client tools is a filter, not nil", func(t *testing.T) {
		s := resolveSet(t, okSet(t)(newToolSet(t, a).Deactivate("a")), nil)
		wantIDs(t, "ActiveTools", s.Apply(CallModelInput{}).ActiveTools)
		wantIDs(t, "zero snapshot", (&ResolvedToolSnapshot{}).Apply(CallModelInput{}).ActiveTools)
	})
}

func TestToolSetConcurrentUse(t *testing.T) {
	a, b := toolSetTool("a"), toolSetTool("b")

	t.Run("mutable set", func(t *testing.T) {
		ts := newMutableToolSet(t, a, b)
		var wg sync.WaitGroup
		run := func(f func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 100 {
					if err := f(); err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		// a and b always change together, so no reader may see them differ.
		run(func() error { _, err := ts.Deactivate("a", "b"); return err })
		run(func() error { _, err := ts.Activate("a", "b"); return err })
		run(func() error {
			_, err := ts.DefineSituations(map[string]SituationConfig{"s": {Disabled: []string{"a"}}})
			return err
		})
		run(func() error {
			s, err := ts.Clone().Resolve(context.Background(), ToolSetPredicateInput{})
			if err == nil && len(s.Enabled) == 1 {
				err = errors.New("observed a partially applied directive: " + s.Enabled[0])
			}
			return err
		})
		wg.Wait()
	})
	t.Run("predicates may modify the set", func(t *testing.T) {
		ts := newMutableToolSet(t, a, b)
		okSet(t)(ts.ActivateWhen("a", func(context.Context, ToolSetPredicateInput) (bool, error) {
			_, err := ts.Deactivate("b")
			return true, err
		}))
		// The running resolution works from the state it started with.
		wantIDs(t, "first", resolveSet(t, ts, nil).ActiveTools, "a", "b")
		wantIDs(t, "second", resolveSet(t, ts, nil).ActiveTools, "a")
	})
	t.Run("lost updates", func(t *testing.T) {
		names := []string{"t0", "t1", "t2", "t3", "t4", "t5", "t6", "t7"}
		var tools []Tool
		for _, n := range names {
			tools = append(tools, toolSetTool(n))
		}
		ts := newMutableToolSet(t, tools...)
		var wg sync.WaitGroup
		for _, n := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := ts.Deactivate(n); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if got := resolveSet(t, ts, nil).Disabled; !slices.Equal(got, names) {
			t.Errorf("Disabled = %v, want %v", got, names)
		}
	})
}
