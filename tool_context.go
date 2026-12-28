package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync"
)

const SharedContextKey = "shared"

type ContextInput map[string]map[string]any

// ToolContextStore holds mutable context keyed by tool name (plus
// SharedContextKey) for one run. It is safe for concurrent use.
type ToolContextStore struct {
	mu        sync.RWMutex
	values    map[string]map[string]any
	schemas   map[string]contextSchema
	listeners []*contextListener
}

type contextListener struct {
	notify func(string, map[string]any)
}

// contextSchema is a normalized copy of a caller's schema. err is set when the
// schema could not be normalized, and fails every update it governs.
type contextSchema struct {
	schema map[string]any
	err    error
}

func NewToolContextStore(initial ContextInput) *ToolContextStore {
	s := &ToolContextStore{values: map[string]map[string]any{}}
	for k, v := range initial {
		s.values[k] = copyAnyMap(v)
	}
	return s
}

func (s *ToolContextStore) Snapshot() map[string]map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]map[string]any{}
	for k, v := range s.values {
		out[k] = copyAnyMap(v)
	}
	return out
}
func (s *ToolContextStore) Get(name string) map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return copyAnyMap(s.values[name])
}

// SetSchema declares the JSON Schema that name's context must satisfy; use
// SharedContextKey for the shared context. Later Set and Merge calls drop keys
// the schema does not declare (unless it sets additionalProperties) and are
// rejected when the result does not validate. Values already stored are not
// checked; see Validate. A nil or empty schema removes the constraint.
func (s *ToolContextStore) SetSchema(name string, schema map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(schema) == 0 {
		delete(s.schemas, name)
		return
	}
	if s.schemas == nil {
		s.schemas = map[string]contextSchema{}
	}
	s.schemas[name] = newContextSchema(schema)
}

// Validate checks the values currently stored for name against its schema. It
// returns nil when name has no schema.
func (s *ToolContextStore) Validate(name string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.validateLocked(name, s.values[name])
}

// Set replaces name's context and notifies listeners. If name has a schema that
// value does not satisfy, it returns an error, leaves the store unchanged, and
// notifies nobody.
func (s *ToolContextStore) Set(name string, value map[string]any) error {
	return s.update(name, value, false)
}

// Merge atomically overlays value on name's context and notifies listeners. The
// merged result must satisfy name's schema, if any; otherwise Merge fails in the
// same way as Set.
func (s *ToolContextStore) Merge(name string, value map[string]any) error {
	return s.update(name, value, true)
}

func (s *ToolContextStore) update(name string, value map[string]any, merge bool) error {
	s.mu.Lock()
	next := map[string]any{}
	if merge {
		next = copyAnyMap(s.values[name])
	}
	schema := s.schemas[name]
	for k, v := range value {
		if schema.declares(k) {
			next[k] = v
		}
	}
	if err := s.validateLocked(name, next); err != nil {
		s.mu.Unlock()
		return err
	}
	s.values[name] = next
	listeners := slices.Clone(s.listeners)
	s.mu.Unlock()
	// Listeners run outside the lock so they may use the store.
	for _, l := range listeners {
		l.notify(name, copyAnyMap(next))
	}
	return nil
}

func (s *ToolContextStore) validateLocked(name string, value map[string]any) error {
	schema, ok := s.schemas[name]
	if !ok {
		return nil
	}
	if err := schema.validate(value); err != nil {
		return fmt.Errorf("context for %q: %w", name, err)
	}
	return nil
}

// Subscribe registers a listener for successful updates and returns a function
// that removes it. The listener receives the updated name and a copy of its
// context.
func (s *ToolContextStore) Subscribe(listener func(string, map[string]any)) (unsubscribe func()) {
	l := &contextListener{notify: listener}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listeners = append(s.listeners, l)
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.listeners = slices.DeleteFunc(s.listeners, func(x *contextListener) bool { return x == l })
	}
}

// newContextSchema round-trips the schema through JSON, which detaches it from
// the caller's maps and gives Go literals such as []string{"id"} the []any shape
// ValidateAgainstSchema understands.
func newContextSchema(schema map[string]any) contextSchema {
	raw, err := json.Marshal(schema)
	if err != nil {
		return contextSchema{err: fmt.Errorf("encode context schema: %w", err)}
	}
	var normalized map[string]any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return contextSchema{err: fmt.Errorf("decode context schema: %w", err)}
	}
	if _, ok := normalized["type"]; !ok {
		normalized["type"] = "object"
	}
	return contextSchema{schema: normalized}
}

// declares reports whether an update may set key.
func (c contextSchema) declares(key string) bool {
	props, ok := c.schema["properties"].(map[string]any)
	if !ok {
		return true
	}
	if _, ok := props[key]; ok {
		return true
	}
	switch extra := c.schema["additionalProperties"].(type) {
	case bool:
		return extra
	case map[string]any:
		return true
	}
	return false
}

func (c contextSchema) validate(value map[string]any) error {
	if c.err != nil {
		return c.err
	}
	// Undeclared keys from the initial values are kept but not checked, so they
	// need not be encodable.
	declared := map[string]any{}
	for k, v := range value {
		if c.declares(k) {
			declared[k] = v
		}
	}
	raw, err := json.Marshal(declared)
	if err != nil {
		return fmt.Errorf("encode context: %w", err)
	}
	return ValidateAgainstSchema(raw, c.schema)
}

func BuildToolExecuteContext(call ParsedToolCall, turn TurnContext, store *ToolContextStore, emit func(any)) ToolExecuteContext {
	var local, shared map[string]any
	if store != nil {
		local = store.Get(call.Name)
		shared = store.Get(SharedContextKey)
	}
	return ToolExecuteContext{ToolCall: call, Turn: turn, Context: local, Shared: shared, Store: store, Emit: emit}
}

func (tc ToolExecuteContext) LocalContext() map[string]any {
	if tc.Store == nil {
		return copyAnyMap(tc.Context)
	}
	return tc.Store.Get(tc.ToolCall.Name)
}

func (tc ToolExecuteContext) SharedContext() map[string]any {
	if tc.Store == nil {
		return copyAnyMap(tc.Shared)
	}
	return tc.Store.Get(SharedContextKey)
}

// SetContext replaces this tool's context. Like the other setters it returns an
// error, leaving the store unchanged, when a declared schema rejects the value,
// and does nothing when the context has no store.
func (tc ToolExecuteContext) SetContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	return tc.Store.Set(tc.ToolCall.Name, value)
}

func (tc ToolExecuteContext) MergeContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	return tc.Store.Merge(tc.ToolCall.Name, value)
}

func (tc ToolExecuteContext) SetSharedContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	return tc.Store.Set(SharedContextKey, value)
}

func (tc ToolExecuteContext) MergeSharedContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	return tc.Store.Merge(SharedContextKey, value)
}

func copyAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
