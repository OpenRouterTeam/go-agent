package agent

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type ctxMap = map[string]any

func ctxObject(properties ctxMap, required ...string) ctxMap {
	// required stays []string: Go callers write it that way.
	return ctxMap{"type": "object", "properties": properties, "required": required}
}

func wantContext(t *testing.T, got, want ctxMap) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("context = %#v, want %#v", got, want)
	}
}

func wantNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func toolCtx(store *ToolContextStore, name string) ToolExecuteContext {
	return BuildToolExecuteContext(ParsedToolCall{Name: name}, TurnContext{}, store, nil)
}

func TestToolContextStoreReturnsDefensiveCopies(t *testing.T) {
	initial := ContextInput{"my_tool": {"key": "original"}}
	store := NewToolContextStore(initial)
	initial["my_tool"]["key"] = "mutated"
	store.Get("my_tool")["key"] = "mutated"
	store.Snapshot()["my_tool"]["key"] = "mutated"
	value := ctxMap{"key": "set"}
	wantContext(t, store.Get("my_tool"), ctxMap{"key": "original"})
	wantNoErr(t, store.Set("my_tool", value))
	value["key"] = "mutated"
	wantContext(t, store.Get("my_tool"), ctxMap{"key": "set"})
	wantContext(t, store.Get("nonexistent"), ctxMap{})
}

func TestToolContextStoreNotifiesUntilUnsubscribed(t *testing.T) {
	store := NewToolContextStore(ContextInput{"my_tool": {"a": 1, "b": 2}})
	type update struct {
		name  string
		value ctxMap
	}
	var got []update
	unsubscribe := store.Subscribe(func(name string, value ctxMap) {
		got = append(got, update{name, value})
		value["a"] = "listener mutation"
		store.Get(name) // listeners may use the store
	})
	others := 0
	store.Subscribe(func(string, ctxMap) { others++ })

	wantNoErr(t, store.Merge("my_tool", ctxMap{"b": 3, "c": 4}))
	if len(got) != 1 || got[0].name != "my_tool" || got[0].value["b"] != 3 {
		t.Fatalf("updates = %+v", got)
	}
	wantContext(t, store.Get("my_tool"), ctxMap{"a": 1, "b": 3, "c": 4})

	unsubscribe()
	unsubscribe()
	wantNoErr(t, store.Set("my_tool", ctxMap{"a": 9}))
	if len(got) != 1 || others != 2 {
		t.Fatalf("after unsubscribe: %d updates, %d on the other listener; want 1 and 2", len(got), others)
	}
}

func TestToolContextStoreMergeIsAtomic(t *testing.T) {
	const writers = 64
	store := NewToolContextStore(nil)
	want := ctxMap{}
	var wg sync.WaitGroup
	for i := range writers {
		key := fmt.Sprint(i)
		want[key] = i
		wg.Go(func() {
			if err := store.Merge("my_tool", ctxMap{key: i}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	wantContext(t, store.Get("my_tool"), want)
}

// Each setter, for both the tool's own and the shared context, must reject an
// invalid value without storing it or notifying anybody.
func TestToolContextSettersEnforceSchema(t *testing.T) {
	for name, set := range map[string]func(ToolExecuteContext, ctxMap) error{
		"SetContext":         ToolExecuteContext.SetContext,
		"MergeContext":       ToolExecuteContext.MergeContext,
		"SetSharedContext":   ToolExecuteContext.SetSharedContext,
		"MergeSharedContext": ToolExecuteContext.MergeSharedContext,
	} {
		t.Run(name, func(t *testing.T) {
			key, read := "my_tool", ToolExecuteContext.LocalContext
			if strings.Contains(name, "Shared") {
				key, read = SharedContextKey, ToolExecuteContext.SharedContext
			}
			store := NewToolContextStore(ContextInput{key: {"count": 0}})
			store.SetSchema(key, ctxObject(ctxMap{"count": ctxMap{"type": "number"}}, "count"))
			updates := 0
			store.Subscribe(func(string, ctxMap) { updates++ })
			tc := toolCtx(store, "my_tool")

			err := set(tc, ctxMap{"count": "not a number"})
			if err == nil || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "count") {
				t.Fatalf("err = %v, want one naming %q and count", err, key)
			}
			wantContext(t, read(tc), ctxMap{"count": 0})
			if updates != 0 {
				t.Fatalf("rejected update notified %d times", updates)
			}

			wantNoErr(t, set(tc, ctxMap{"count": 1, "notInSchema": "ignored"}))
			// Visible through the same context, with undeclared keys dropped.
			wantContext(t, read(tc), ctxMap{"count": 1})
			if updates != 1 {
				t.Fatalf("updates = %d, want 1", updates)
			}
		})
	}
}

func TestToolContextMergeValidatesWholeObject(t *testing.T) {
	store := NewToolContextStore(ContextInput{SharedContextKey: {"role": "guest"}})
	str := ctxMap{"type": "string"}
	store.SetSchema(SharedContextKey, ctxObject(ctxMap{"role": str, "access": str, "note": str}, "role", "access"))
	tc := toolCtx(store, "my_tool")

	// The field is valid on its own; the merged object lacks "access".
	if err := tc.MergeSharedContext(ctxMap{"note": "hi"}); err == nil {
		t.Fatal("merge that leaves the object invalid was accepted")
	}
	wantContext(t, tc.SharedContext(), ctxMap{"role": "guest"})

	wantNoErr(t, tc.MergeSharedContext(ctxMap{"access": "read"}))
	wantNoErr(t, tc.MergeSharedContext(ctxMap{"note": "hi"}))
	wantContext(t, tc.SharedContext(), ctxMap{"role": "guest", "access": "read", "note": "hi"})

	// Set replaces, so required keys must be supplied again.
	if err := tc.SetSharedContext(ctxMap{"access": "write"}); err == nil {
		t.Fatal("replacement missing a required key was accepted")
	}
}

func TestToolContextSchemaKeyFiltering(t *testing.T) {
	props := ctxMap{"apiKey": ctxMap{"type": "string"}}
	t.Run("initial undeclared values survive a merge", func(t *testing.T) {
		extra := make(chan int) // not encodable, and not the schema's business
		store := NewToolContextStore(ContextInput{"my_tool": {"apiKey": "old", "extra": extra}})
		store.SetSchema("my_tool", ctxObject(props))
		wantNoErr(t, store.Merge("my_tool", ctxMap{"apiKey": "new", "other": 1}))
		wantContext(t, store.Get("my_tool"), ctxMap{"apiKey": "new", "extra": extra})
	})
	for name, tc := range map[string]struct {
		schema ctxMap
		keeps  bool
	}{
		"additionalProperties false":  {ctxMap{"properties": props, "additionalProperties": false}, false},
		"additionalProperties true":   {ctxMap{"properties": props, "additionalProperties": true}, true},
		"additionalProperties schema": {ctxMap{"properties": props, "additionalProperties": ctxMap{}}, true},
		"no properties":               {ctxMap{"type": "object"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewToolContextStore(nil)
			store.SetSchema("my_tool", tc.schema)
			wantNoErr(t, store.Set("my_tool", ctxMap{"apiKey": "k", "other": 1}))
			if _, kept := store.Get("my_tool")["other"]; kept != tc.keeps {
				t.Fatalf("undeclared key kept = %v, want %v", kept, tc.keeps)
			}
			if err := store.Set("my_tool", ctxMap{"apiKey": 1}); (err == nil) != (name == "no properties") {
				t.Fatalf("invalid apiKey err = %v", err)
			}
		})
	}
}

func TestToolContextStoreSchemaLifecycle(t *testing.T) {
	store := NewToolContextStore(ContextInput{"my_tool": {"apiKey": 123}, "other": {"apiKey": 123}})
	schema := ctxObject(ctxMap{"apiKey": ctxMap{"type": "string"}}, "apiKey")
	store.SetSchema("my_tool", schema)
	delete(schema, "properties") // the store keeps its own copy

	if err := store.Validate("my_tool"); err == nil {
		t.Fatal("invalid initial context passed Validate")
	}
	wantNoErr(t, store.Validate("other"))
	wantNoErr(t, store.Set("other", ctxMap{"apiKey": 1})) // schemas are per name

	if err := store.Set("my_tool", nil); err == nil {
		t.Fatal("nil context passed a schema with required keys")
	}
	if err := store.Set("my_tool", ctxMap{"apiKey": func() {}}); err == nil {
		t.Fatal("unencodable value was accepted")
	}

	store.SetSchema("my_tool", nil)
	wantNoErr(t, store.Validate("my_tool"))
	wantNoErr(t, store.Set("my_tool", ctxMap{"apiKey": 5, "free": true}))
	wantContext(t, store.Get("my_tool"), ctxMap{"apiKey": 5, "free": true})

	store.SetSchema("my_tool", ctxMap{"properties": make(chan int)})
	if err := store.Set("my_tool", ctxMap{}); err == nil {
		t.Fatal("an unusable schema must not silently disable validation")
	}
}

func TestToolContextIsolationAndSharing(t *testing.T) {
	store := NewToolContextStore(ContextInput{"tool_a": {"count": 0}, "tool_b": {"count": 100}, SharedContextKey: {"sessionId": "sess-1"}})
	a, b := toolCtx(store, "tool_a"), toolCtx(store, "tool_b")
	wantNoErr(t, a.SetContext(ctxMap{"count": 1}))
	wantNoErr(t, a.SetSharedContext(ctxMap{"sessionId": "sess-2"}))
	wantContext(t, a.LocalContext(), ctxMap{"count": 1})
	wantContext(t, b.LocalContext(), ctxMap{"count": 100})
	wantContext(t, b.SharedContext(), ctxMap{"sessionId": "sess-2"})
	// A context built for a later call sees the mutation.
	wantContext(t, toolCtx(store, "tool_a").Context, ctxMap{"count": 1})
}

func TestToolContextWithoutStore(t *testing.T) {
	tc := toolCtx(nil, "my_tool")
	wantNoErr(t, tc.SetContext(ctxMap{"a": 1}))
	wantNoErr(t, tc.MergeContext(ctxMap{"a": 1}))
	wantNoErr(t, tc.SetSharedContext(ctxMap{"a": 1}))
	wantNoErr(t, tc.MergeSharedContext(ctxMap{"a": 1}))
	wantContext(t, tc.LocalContext(), ctxMap{})
	wantContext(t, tc.SharedContext(), ctxMap{})
}
