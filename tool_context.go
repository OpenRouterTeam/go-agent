package agent

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

const SharedContextKey = "shared"

type ContextInput map[string]map[string]any

type ToolContextStore struct {
	mu        sync.RWMutex
	values    map[string]map[string]any
	listeners []func(string, map[string]any)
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
func (s *ToolContextStore) Set(name string, value map[string]any) {
	s.mu.Lock()
	s.values[name] = copyAnyMap(value)
	listeners := append([]func(string, map[string]any){}, s.listeners...)
	s.mu.Unlock()
	for _, l := range listeners {
		l(name, copyAnyMap(value))
	}
}
func (s *ToolContextStore) Merge(name string, value map[string]any) {
	cur := s.Get(name)
	for k, v := range value {
		cur[k] = v
	}
	s.Set(name, cur)
}
func (s *ToolContextStore) Subscribe(listener func(string, map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listeners = append(s.listeners, listener)
}

func BuildToolExecuteContext(call ParsedToolCall, turn TurnContext, store *ToolContextStore, emit func(any)) ToolExecuteContext {
	var local, shared map[string]any
	if store != nil {
		local = store.Get(call.Name)
		shared = store.Get(SharedContextKey)
	}
	if turn.ToolCall == nil {
		// Thread the executed call into the turn context when the caller
		// did not supply one (upstream #91): every execution path has the
		// call in hand.
		turn.ToolCall = toOutputFunctionCallItem(call)
	}
	return ToolExecuteContext{ToolCall: call, Turn: turn, Context: local, Shared: shared, Store: store, Emit: emit, CallID: call.CallID}
}

// toOutputFunctionCallItem converts an executed call back to the wire-shaped
// function_call item. Arguments are re-serialized (semantically equal to the
// wire arguments, not guaranteed byte-identical).
func toOutputFunctionCallItem(call ParsedToolCall) *components.OutputFunctionCallItem {
	args := "{}"
	if call.Arguments != nil {
		if b, err := json.Marshal(call.Arguments); err == nil {
			args = string(b)
		}
	} else if call.RawArgs != "" {
		args = call.RawArgs
	}
	id := call.ID
	if id == "" {
		id = call.CallID
	}
	return &components.OutputFunctionCallItem{ID: &id, CallID: call.CallID, Name: call.Name, Arguments: args, Type: components.OutputFunctionCallItemTypeFunctionCall}
}

// validateContextUpdate filters partial to the schema's declared properties,
// validates each key against its property schema, then validates the merged
// context (existing values plus the update) against the full schema so
// object-level constraints are enforced before anything is stored
// (upstream #161). No schema means no validation.
func validateContextUpdate(partial map[string]any, schema map[string]any, existing map[string]any) (map[string]any, error) {
	if len(schema) == 0 {
		return partial, nil
	}
	props, _ := schema["properties"].(map[string]any)
	parsed := map[string]any{}
	for k, v := range partial {
		propSchema, ok := props[k].(map[string]any)
		if props != nil && !ok {
			continue
		}
		value, err := parseAgainstOutputSchema(v, propSchema)
		if err != nil {
			return nil, fmt.Errorf("context field %q: %w", k, err)
		}
		parsed[k] = value
	}
	merged := copyAnyMap(existing)
	for k, v := range parsed {
		merged[k] = v
	}
	if err := validateAny(merged, schema); err != nil {
		return nil, fmt.Errorf("context: %w", err)
	}
	return parsed, nil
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

// SetContext replaces this tool's context entry. With a ContextSchema the
// value is validated first; an invalid update returns an error and leaves the
// stored context unchanged.
func (tc ToolExecuteContext) SetContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	parsed, err := validateContextUpdate(value, tc.contextSchema, nil)
	if err != nil {
		return err
	}
	tc.Store.Set(tc.ToolCall.Name, parsed)
	return nil
}

// MergeContext merges value into this tool's context entry (validated
// against the ContextSchema when one is declared).
func (tc ToolExecuteContext) MergeContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	parsed, err := validateContextUpdate(value, tc.contextSchema, tc.Store.Get(tc.ToolCall.Name))
	if err != nil {
		return err
	}
	tc.Store.Merge(tc.ToolCall.Name, parsed)
	return nil
}

// SetSharedContext replaces the shared context entry (validated against
// CallModelInput.SharedContextSchema when one is declared).
func (tc ToolExecuteContext) SetSharedContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	parsed, err := validateContextUpdate(value, tc.sharedSchema, nil)
	if err != nil {
		return err
	}
	tc.Store.Set(SharedContextKey, parsed)
	return nil
}

// MergeSharedContext merges value into the shared context entry.
func (tc ToolExecuteContext) MergeSharedContext(value map[string]any) error {
	if tc.Store == nil {
		return nil
	}
	parsed, err := validateContextUpdate(value, tc.sharedSchema, tc.Store.Get(SharedContextKey))
	if err != nil {
		return err
	}
	tc.Store.Merge(SharedContextKey, parsed)
	return nil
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
