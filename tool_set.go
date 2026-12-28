package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
)

// ToolSetOptions configures CreateToolSet.
type ToolSetOptions struct {
	Tools []Tool
	// Mutable makes directive methods modify the set in place and return the
	// receiver. By default they leave the receiver alone and return a new set.
	Mutable bool
}

// toolActivation is the last directive applied to a tool. Predicate is set only
// for the two conditional directives.
type toolActivation struct {
	directive ToolDirective
	predicate ToolSetPredicate
	situation bool
}

// ToolSet is an ordered set of tools whose members can be switched on and off,
// statically or by predicate, and overlaid with named situations. Every tool is
// active until a directive says otherwise, and the last directive for a tool
// wins.
//
// Tools are addressed by ToolID: the function name for client tools, the stable
// server tool ID (by default "server:<type>") for server tools.
//
// Directive methods validate all their arguments before changing anything, so a
// failed call never leaves a set partially updated. A ToolSet is safe for
// concurrent use in both modes and must not be copied; use Clone.
type ToolSet struct {
	// Fixed at construction and shared between derived sets.
	tools   []Tool
	ids     []string
	known   map[string]struct{}
	mutable bool

	// mu guards the map fields. The maps themselves are copy-on-write: they are
	// never modified once stored here, so they can be shared between sets and
	// read without the lock after being loaded.
	mu         sync.RWMutex
	activation map[string]toolActivation
	situations map[string]map[string]toolActivation
}

// CreateToolSet builds a ToolSet with every tool active. It fails if two tools
// share an ID or if a tool is nil.
func CreateToolSet(opts ToolSetOptions) (*ToolSet, error) {
	ts := &ToolSet{
		tools:   append([]Tool{}, opts.Tools...),
		ids:     make([]string, 0, len(opts.Tools)),
		known:   make(map[string]struct{}, len(opts.Tools)),
		mutable: opts.Mutable,
	}
	for i, t := range ts.tools {
		if t == nil {
			return nil, fmt.Errorf("tool at index %d is nil", i)
		}
		id := ToolID(t)
		if _, dup := ts.known[id]; dup {
			//lint:ignore ST1005 message matches upstream
			return nil, fmt.Errorf("Duplicate tool ID: %q", id)
		}
		ts.known[id] = struct{}{}
		ts.ids = append(ts.ids, id)
	}
	return ts, nil
}

// Tools returns all tools in construction order, regardless of their state.
func (ts *ToolSet) Tools() []Tool { return append([]Tool{}, ts.tools...) }

// Activate switches the named tools on.
func (ts *ToolSet) Activate(ids ...string) (*ToolSet, error) {
	return ts.setStatic(ToolDirectiveActivate, ids)
}

// Deactivate switches the named tools off.
func (ts *ToolSet) Deactivate(ids ...string) (*ToolSet, error) {
	return ts.setStatic(ToolDirectiveDeactivate, ids)
}

// ActivateWhen makes a tool active only when predicate returns true.
func (ts *ToolSet) ActivateWhen(id string, predicate ToolSetPredicate) (*ToolSet, error) {
	return ts.setConditional(ToolDirectiveActivateWhen, id, predicate)
}

// ActivateWhenMap is ActivateWhen for several tools at once. Nil predicates are
// ignored.
func (ts *ToolSet) ActivateWhenMap(predicates map[string]ToolSetPredicate) (*ToolSet, error) {
	return ts.setConditionalMap(ToolDirectiveActivateWhen, predicates)
}

// DeactivateWhen makes a tool inactive only when predicate returns true.
func (ts *ToolSet) DeactivateWhen(id string, predicate ToolSetPredicate) (*ToolSet, error) {
	return ts.setConditional(ToolDirectiveDeactivateWhen, id, predicate)
}

// DeactivateWhenMap is DeactivateWhen for several tools at once. Nil predicates
// are ignored.
func (ts *ToolSet) DeactivateWhenMap(predicates map[string]ToolSetPredicate) (*ToolSet, error) {
	return ts.setConditionalMap(ToolDirectiveDeactivateWhen, predicates)
}

// DefineSituations registers named overlays for ResolveSituation, replacing any
// defined earlier.
func (ts *ToolSet) DefineSituations(situations map[string]SituationConfig) (*ToolSet, error) {
	next := make(map[string]map[string]toolActivation, len(situations))
	// Sorted so that the reported error is deterministic.
	for _, name := range slices.Sorted(maps.Keys(situations)) {
		overlay, err := ts.buildSituation(name, situations[name])
		if err != nil {
			return nil, err
		}
		next[name] = overlay
	}

	if ts.mutable {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		ts.situations = next
		return ts, nil
	}
	return ts.derive(ts.activation, next, false), nil
}

// Resolve evaluates the set, without any situation, against input. Predicates
// run in construction order; the first error stops resolution.
func (ts *ToolSet) Resolve(ctx context.Context, input ToolSetPredicateInput) (*ResolvedToolSnapshot, error) {
	activation, _ := ts.load()
	return ts.resolve(ctx, activation, input)
}

// InferTools is an alias of Resolve kept for parity with upstream. Prefer
// Resolve.
func (ts *ToolSet) InferTools(ctx context.Context, input ToolSetPredicateInput) (*ResolvedToolSnapshot, error) {
	return ts.Resolve(ctx, input)
}

// ResolveSituation is Resolve with the named situation laid over the set.
func (ts *ToolSet) ResolveSituation(ctx context.Context, name string, input ToolSetPredicateInput) (*ResolvedToolSnapshot, error) {
	activation, situations := ts.load()
	overlay, ok := situations[name]
	if !ok {
		//lint:ignore ST1005 message matches upstream
		return nil, fmt.Errorf("Unknown situation: %q", name)
	}
	return ts.resolve(ctx, mergeActivation(activation, overlay), input)
}

// Clone returns an independent copy with the same mutability.
func (ts *ToolSet) Clone() *ToolSet { return ts.CloneWithMutability(ts.mutable) }

// CloneWithMutability returns an independent copy with the given mutability.
func (ts *ToolSet) CloneWithMutability(mutable bool) *ToolSet {
	activation, situations := ts.load()
	return ts.derive(activation, situations, mutable)
}

func (ts *ToolSet) load() (map[string]toolActivation, map[string]map[string]toolActivation) {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.activation, ts.situations
}

func (ts *ToolSet) derive(activation map[string]toolActivation, situations map[string]map[string]toolActivation, mutable bool) *ToolSet {
	return &ToolSet{
		tools:      ts.tools,
		ids:        ts.ids,
		known:      ts.known,
		mutable:    mutable,
		activation: activation,
		situations: situations,
	}
}

func (ts *ToolSet) assertKnown(id string) error {
	if _, ok := ts.known[id]; !ok {
		//lint:ignore ST1005 message matches upstream
		return fmt.Errorf("Unknown tool: %q", id)
	}
	return nil
}

func (ts *ToolSet) setStatic(directive ToolDirective, ids []string) (*ToolSet, error) {
	changes := make(map[string]toolActivation, len(ids))
	for _, id := range ids {
		if err := ts.assertKnown(id); err != nil {
			return nil, err
		}
		changes[id] = toolActivation{directive: directive}
	}
	return ts.apply(changes), nil
}

func (ts *ToolSet) setConditional(directive ToolDirective, id string, predicate ToolSetPredicate) (*ToolSet, error) {
	if predicate == nil {
		return nil, errors.New("activateWhen/deactivateWhen requires a predicate when called with a name")
	}
	return ts.setConditionalMap(directive, map[string]ToolSetPredicate{id: predicate})
}

func (ts *ToolSet) setConditionalMap(directive ToolDirective, predicates map[string]ToolSetPredicate) (*ToolSet, error) {
	if predicates == nil {
		return nil, errors.New("activateWhen/deactivateWhen requires a name+predicate or predicate map")
	}
	changes := make(map[string]toolActivation, len(predicates))
	for _, id := range slices.Sorted(maps.Keys(predicates)) {
		if predicates[id] == nil {
			continue
		}
		if err := ts.assertKnown(id); err != nil {
			return nil, err
		}
		changes[id] = toolActivation{directive: directive, predicate: predicates[id]}
	}
	return ts.apply(changes), nil
}

// apply records already-validated changes on the receiver or on a new set,
// depending on mutability.
func (ts *ToolSet) apply(changes map[string]toolActivation) *ToolSet {
	if ts.mutable {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		ts.activation = mergeActivation(ts.activation, changes)
		return ts
	}
	return ts.derive(mergeActivation(ts.activation, changes), ts.situations, false)
}

func (ts *ToolSet) buildSituation(name string, config SituationConfig) (map[string]toolActivation, error) {
	overlay := make(map[string]toolActivation)
	add := func(id string, entry toolActivation) error {
		if err := ts.assertKnown(id); err != nil {
			return err
		}
		if _, dup := overlay[id]; dup {
			//lint:ignore ST1005 message matches upstream
			return fmt.Errorf("Situation %q lists tool %q more than once (across enabled/disabled/conditional)", name, id)
		}
		entry.situation = true
		overlay[id] = entry
		return nil
	}

	for _, id := range config.Enabled {
		if err := add(id, toolActivation{directive: ToolDirectiveActivate}); err != nil {
			return nil, err
		}
	}
	for _, id := range config.Disabled {
		if err := add(id, toolActivation{directive: ToolDirectiveDeactivate}); err != nil {
			return nil, err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(config.Conditional)) {
		rule := config.Conditional[id]
		if rule == nil {
			continue
		}
		mode := rule.Mode
		if mode == "" {
			mode = ToolDirectiveActivateWhen
		}
		if err := add(id, toolActivation{directive: mode, predicate: rule.Predicate}); err != nil {
			return nil, err
		}
		if rule.Predicate == nil || (mode != ToolDirectiveActivateWhen && mode != ToolDirectiveDeactivateWhen) {
			//lint:ignore ST1005 message matches upstream
			return nil, fmt.Errorf("Situation %q: conditional rule for tool %q must be a function or { mode, predicate } object", name, id)
		}
	}
	return overlay, nil
}

func (ts *ToolSet) resolve(ctx context.Context, activation map[string]toolActivation, input ToolSetPredicateInput) (*ResolvedToolSnapshot, error) {
	out := &ResolvedToolSnapshot{
		Tools:        []Tool{},
		ActiveTools:  []string{},
		Enabled:      []string{},
		Disabled:     []string{},
		StatusByTool: make(map[string]ToolStatusEntry, len(ts.ids)),
	}
	for i, id := range ts.ids {
		status := ToolStatusEntry{Enabled: true, Reason: ToolStatusReasonDefault}
		if entry, ok := activation[id]; ok {
			var err error
			if status, err = entry.evaluate(ctx, input); err != nil {
				return nil, fmt.Errorf("evaluating %s predicate for tool %q: %w", entry.directive, id, err)
			}
		}
		out.StatusByTool[id] = status
		if !status.Enabled {
			out.Disabled = append(out.Disabled, id)
			continue
		}
		out.Tools = append(out.Tools, ts.tools[i])
		out.Enabled = append(out.Enabled, id)
		if !IsServerTool(ts.tools[i]) {
			out.ActiveTools = append(out.ActiveTools, id)
		}
	}
	return out, nil
}

func (a toolActivation) evaluate(ctx context.Context, input ToolSetPredicateInput) (ToolStatusEntry, error) {
	status := ToolStatusEntry{
		Enabled:   a.directive == ToolDirectiveActivate,
		Reason:    ToolStatusReason(a.directive),
		Directive: a.directive,
	}
	if a.situation {
		status.Reason = ToolStatusReasonSituation
	}
	if a.predicate != nil {
		matched, err := a.predicate(ctx, input)
		if err != nil {
			return ToolStatusEntry{}, err
		}
		status.Enabled = matched == (a.directive == ToolDirectiveActivateWhen)
		status.Predicate = true
	}
	return status, nil
}

// mergeActivation returns a new map holding base overridden by changes.
func mergeActivation(base, changes map[string]toolActivation) map[string]toolActivation {
	out := make(map[string]toolActivation, len(base)+len(changes))
	maps.Copy(out, base)
	maps.Copy(out, changes)
	return out
}
