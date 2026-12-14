package agent

// Port of upstream src/lib/tool-set.ts + src/lib/tool-set-types.ts.
//
// Upstream tracks a three-way compile-time partition (enabled / disabled /
// conditional) at the type level. Go cannot express that, so only the
// runtime behavior is ported: every snapshot returned by Resolve /
// ResolveSituation is exact at runtime, exactly as upstream's runtime arrays
// and statusByTool are.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// ─── identity ───────────────────────────────────────────────────────────────

// ToolSetID returns the tool-set identity of a tool:
//   - client tools: ToolName() (upstream `function.name`)
//   - server tools: ServerToolID() when the tool exposes a non-empty one
//     (upstream explicit `id`), otherwise "server:"+ToolName() as a fallback
//     for hand-written server tools without a stable id.
//
// Server ids are prefixed so they can never collide with a client name.
func ToolSetID(t Tool) string {
	if t == nil {
		return ""
	}
	if IsServerTool(t) {
		if s, ok := t.(interface{ ServerToolID() string }); ok {
			if id := s.ServerToolID(); id != "" {
				return id
			}
		}
		return "server:" + t.ToolName()
	}
	return t.ToolName()
}

// ─── activation input / predicates ──────────────────────────────────────────

// ActivationInput is passed to every activation predicate (upstream
// ActivationInput). Both fields are optional; Resolve with a zero value
// mirrors upstream `resolve()` / `resolve({})`.
type ActivationInput struct {
	State   *ConversationState
	Context map[string]any
}

// ActivationPredicate decides whether a conditional tool is "on". For
// ActivateWhen rules true means active; for DeactivateWhen rules true means
// inactive. A non-nil error aborts Resolve / ResolveSituation.
type ActivationPredicate func(ctx context.Context, in ActivationInput) (bool, error)

// ─── status ─────────────────────────────────────────────────────────────────

// StatusReason explains why a tool resolved the way it did.
type StatusReason string

const (
	StatusReasonDefault        StatusReason = "default"
	StatusReasonActivate       StatusReason = "activate"
	StatusReasonDeactivate     StatusReason = "deactivate"
	StatusReasonActivateWhen   StatusReason = "activateWhen"
	StatusReasonDeactivateWhen StatusReason = "deactivateWhen"
	StatusReasonSituation      StatusReason = "situation"
)

// ActivationDirective is the last applicable directive for a tool before
// predicates ran. The empty string means "construction default" (upstream:
// `directive` absent).
type ActivationDirective string

const (
	ActivationDirectiveNone           ActivationDirective = ""
	ActivationDirectiveActivate       ActivationDirective = "activate"
	ActivationDirectiveDeactivate     ActivationDirective = "deactivate"
	ActivationDirectiveActivateWhen   ActivationDirective = "activateWhen"
	ActivationDirectiveDeactivateWhen ActivationDirective = "deactivateWhen"
)

// ToolStatusEntry is one entry of ResolvedToolSnapshot.StatusByTool.
type ToolStatusEntry struct {
	Enabled bool
	Reason  StatusReason
	// Directive is empty when the tool is still at its construction default.
	Directive ActivationDirective
	// Predicate is true when the final state depended on a runtime predicate.
	Predicate bool
}

// ToolSetCallModelInput is the spread-safe subset of a snapshot meant to be
// copied into CallModelInput (Tools + ActiveTools).
type ToolSetCallModelInput struct {
	Tools       []Tool
	ActiveTools []string
}

// ResolvedToolSnapshot is what Resolve / ResolveSituation / InferTools return.
//
// All slices are non-nil (possibly empty) and in construction order. In
// particular ActiveTools is never nil, so copying it into
// CallModelInput.ActiveTools always applies a filter (nil would mean "no
// filter").
type ResolvedToolSnapshot struct {
	// Tools holds active tools only (client + server).
	Tools []Tool
	// ActiveTools holds active client tool names only (callModel wire
	// format). Server ids are omitted: callModel never filters server tools
	// by ActiveTools, they are already narrowed via Tools.
	ActiveTools []string
	// CallModel contains independent copies of Tools and ActiveTools.
	CallModel ToolSetCallModelInput
	// Enabled are ids (client + server) that resolved active.
	Enabled []string
	// Disabled are ids (client + server) that resolved inactive.
	Disabled []string
	// StatusByTool is exhaustive: every known id is present.
	StatusByTool map[string]ToolStatusEntry
}

// ─── situations ─────────────────────────────────────────────────────────────

// SituationMode selects how a situation's conditional rule is applied.
type SituationMode string

const (
	// SituationModeActivateWhen (default when Mode is empty): inactive until
	// the predicate returns true.
	SituationModeActivateWhen SituationMode = "activateWhen"
	// SituationModeDeactivateWhen: active until the predicate returns true.
	SituationModeDeactivateWhen SituationMode = "deactivateWhen"
)

// SituationConditionalRule is a conditional rule inside a situation. A zero
// value is ignored (upstream: `undefined` entries are skipped); a rule with a
// nil Predicate but a non-empty Mode, or an unknown Mode, is rejected.
type SituationConditionalRule struct {
	Mode      SituationMode
	Predicate ActivationPredicate
}

// SituationConfig is a declarative partition overlay for one named
// situation. Ids not mentioned keep the base ToolSet partition.
type SituationConfig struct {
	Enabled     []string
	Disabled    []string
	Conditional map[string]SituationConditionalRule
}

// ─── ToolSet ────────────────────────────────────────────────────────────────

// ToolSetConfig configures CreateToolSet.
type ToolSetConfig struct {
	Tools []Tool
	// Mutable makes mutators modify the receiver in place and return it.
	// Default (false): every mutator returns a new *ToolSet.
	Mutable bool
}

type toolSetEntryKind int

const (
	toolSetKindStatic toolSetEntryKind = iota
	toolSetKindActivateWhen
	toolSetKindDeactivateWhen
)

type toolSetActivationEntry struct {
	kind      toolSetEntryKind
	active    bool // static only
	predicate ActivationPredicate
	// source is "activate"/"deactivate"/"activateWhen"/"deactivateWhen"/"situation".
	source StatusReason
}

type toolSetSituationConditional struct {
	id        string
	mode      SituationMode
	predicate ActivationPredicate
}

type toolSetSituation struct {
	enabled     []string
	disabled    []string
	conditional []toolSetSituationConditional
}

type toolSetIndex struct {
	orderedTools []Tool
	orderedIDs   []string
	toolByID     map[string]Tool
}

// ToolSet is an immutable-by-default set of tools with per-tool activation
// directives and optional named situations (upstream ToolSet).
//
// Directive precedence is last-call-wins per tool id: each Activate /
// Deactivate / ActivateWhen / DeactivateWhen replaces any earlier directive
// for the same id. Tools with no directive are active ("default").
// ResolveSituation overlays the situation's directives on top of the base
// directives for the ids it mentions.
//
// A ToolSet is safe for concurrent use.
type ToolSet struct {
	index   *toolSetIndex
	mutable bool

	mu         sync.RWMutex
	activation map[string]toolSetActivationEntry
	situations map[string]toolSetSituation
}

// CreateToolSet constructs a ToolSet. Every tool starts active. It returns an
// error on a nil tool or a duplicate tool-set id.
func CreateToolSet(config ToolSetConfig) (*ToolSet, error) {
	idx := &toolSetIndex{
		orderedTools: make([]Tool, 0, len(config.Tools)),
		orderedIDs:   make([]string, 0, len(config.Tools)),
		toolByID:     make(map[string]Tool, len(config.Tools)),
	}
	for i, t := range config.Tools {
		if t == nil {
			return nil, fmt.Errorf("tool set: tool at index %d is nil", i)
		}
		id := ToolSetID(t)
		if _, dup := idx.toolByID[id]; dup {
			return nil, fmt.Errorf("duplicate tool ID: %q", id)
		}
		idx.toolByID[id] = t
		idx.orderedIDs = append(idx.orderedIDs, id)
		idx.orderedTools = append(idx.orderedTools, t)
	}
	return &ToolSet{
		index:      idx,
		mutable:    config.Mutable,
		activation: map[string]toolSetActivationEntry{},
		situations: map[string]toolSetSituation{},
	}, nil
}

// Tools returns all tools in construction order, regardless of activation.
func (ts *ToolSet) Tools() []Tool {
	return append([]Tool(nil), ts.index.orderedTools...)
}

// IDs returns every known tool-set id in construction order.
func (ts *ToolSet) IDs() []string {
	return append([]string(nil), ts.index.orderedIDs...)
}

// IsMutable reports whether mutators modify this instance in place.
func (ts *ToolSet) IsMutable() bool { return ts.mutable }

func (ts *ToolSet) assertKnown(id string) error {
	if _, ok := ts.index.toolByID[id]; !ok {
		return fmt.Errorf("unknown tool: %q", id)
	}
	return nil
}

func (ts *ToolSet) withActivationMutation(mutate func(map[string]toolSetActivationEntry)) *ToolSet {
	if ts.mutable {
		ts.mu.Lock()
		mutate(ts.activation)
		ts.mu.Unlock()
		return ts
	}
	ts.mu.RLock()
	next := toolSetCloneActivation(ts.activation)
	situations := ts.situations // immutable instances never mutate this map
	ts.mu.RUnlock()
	mutate(next)
	return &ToolSet{index: ts.index, mutable: false, activation: next, situations: situations}
}

// Activate statically enables the given ids. Every id is validated before
// anything is applied; an unknown id returns an error and leaves the
// receiver untouched.
func (ts *ToolSet) Activate(ids ...string) (*ToolSet, error) {
	return ts.setStatic(ids, true, StatusReasonActivate)
}

// Deactivate statically disables the given ids (see Activate for errors).
func (ts *ToolSet) Deactivate(ids ...string) (*ToolSet, error) {
	return ts.setStatic(ids, false, StatusReasonDeactivate)
}

func (ts *ToolSet) setStatic(ids []string, active bool, source StatusReason) (*ToolSet, error) {
	for _, id := range ids {
		if err := ts.assertKnown(id); err != nil {
			return nil, err
		}
	}
	list := append([]string(nil), ids...)
	return ts.withActivationMutation(func(m map[string]toolSetActivationEntry) {
		for _, id := range list {
			m[id] = toolSetActivationEntry{kind: toolSetKindStatic, active: active, source: source}
		}
	}), nil
}

// ActivateWhen makes id conditional: inactive unless predicate returns true.
func (ts *ToolSet) ActivateWhen(id string, predicate ActivationPredicate) (*ToolSet, error) {
	if predicate == nil {
		return nil, errors.New("activateWhen/deactivateWhen requires a predicate when called with a name")
	}
	return ts.ActivateWhenMap(map[string]ActivationPredicate{id: predicate})
}

// DeactivateWhen makes id conditional: active unless predicate returns true.
func (ts *ToolSet) DeactivateWhen(id string, predicate ActivationPredicate) (*ToolSet, error) {
	if predicate == nil {
		return nil, errors.New("activateWhen/deactivateWhen requires a predicate when called with a name")
	}
	return ts.DeactivateWhenMap(map[string]ActivationPredicate{id: predicate})
}

// ActivateWhenMap is the predicate-map overload of ActivateWhen. Nil
// predicates are skipped (upstream filters non-function values). Every id is
// validated (in sorted order) before anything is applied.
func (ts *ToolSet) ActivateWhenMap(predicates map[string]ActivationPredicate) (*ToolSet, error) {
	return ts.setConditional(predicates, toolSetKindActivateWhen, StatusReasonActivateWhen)
}

// DeactivateWhenMap is the predicate-map overload of DeactivateWhen.
func (ts *ToolSet) DeactivateWhenMap(predicates map[string]ActivationPredicate) (*ToolSet, error) {
	return ts.setConditional(predicates, toolSetKindDeactivateWhen, StatusReasonDeactivateWhen)
}

func (ts *ToolSet) setConditional(predicates map[string]ActivationPredicate, kind toolSetEntryKind, source StatusReason) (*ToolSet, error) {
	ids := toolSetSortedKeys(predicates)
	entries := make(map[string]ActivationPredicate, len(ids))
	for _, id := range ids {
		p := predicates[id]
		if p == nil {
			continue
		}
		if err := ts.assertKnown(id); err != nil {
			return nil, err
		}
		entries[id] = p
	}
	return ts.withActivationMutation(func(m map[string]toolSetActivationEntry) {
		for id, p := range entries {
			m[id] = toolSetActivationEntry{kind: kind, predicate: p, source: source}
		}
	}), nil
}

// DefineSituations registers named situations, replacing any previously
// defined ones (last-call-wins at the registry level). It returns an error on
// unknown ids, an id listed more than once within one situation (across
// Enabled/Disabled/Conditional), or a malformed conditional rule. Situations
// and conditional ids are validated in sorted order for deterministic errors.
func (ts *ToolSet) DefineSituations(situations map[string]SituationConfig) (*ToolSet, error) {
	next := make(map[string]toolSetSituation, len(situations))
	for _, name := range toolSetSortedKeys(situations) {
		cfg := situations[name]
		seen := map[string]struct{}{}
		record := func(id string) error {
			if err := ts.assertKnown(id); err != nil {
				return err
			}
			if _, dup := seen[id]; dup {
				return fmt.Errorf("situation %q lists tool %q more than once (across enabled/disabled/conditional)", name, id)
			}
			seen[id] = struct{}{}
			return nil
		}
		for _, id := range cfg.Enabled {
			if err := record(id); err != nil {
				return nil, err
			}
		}
		for _, id := range cfg.Disabled {
			if err := record(id); err != nil {
				return nil, err
			}
		}
		var conditional []toolSetSituationConditional
		for _, id := range toolSetSortedKeys(cfg.Conditional) {
			rule := cfg.Conditional[id]
			if rule.Mode == "" && rule.Predicate == nil {
				continue // upstream: undefined entries are ignored
			}
			if err := record(id); err != nil {
				return nil, err
			}
			mode := rule.Mode
			if mode == "" {
				mode = SituationModeActivateWhen
			}
			if rule.Predicate == nil || (mode != SituationModeActivateWhen && mode != SituationModeDeactivateWhen) {
				return nil, fmt.Errorf("situation %q: conditional rule for tool %q must be a function or { mode, predicate } object", name, id)
			}
			conditional = append(conditional, toolSetSituationConditional{id: id, mode: mode, predicate: rule.Predicate})
		}
		next[name] = toolSetSituation{
			enabled:     append([]string(nil), cfg.Enabled...),
			disabled:    append([]string(nil), cfg.Disabled...),
			conditional: conditional,
		}
	}

	if ts.mutable {
		ts.mu.Lock()
		ts.situations = next
		ts.mu.Unlock()
		return ts, nil
	}
	ts.mu.RLock()
	activation := toolSetCloneActivation(ts.activation)
	ts.mu.RUnlock()
	return &ToolSet{index: ts.index, mutable: false, activation: activation, situations: next}, nil
}

// SituationNames returns the defined situation names, sorted.
func (ts *ToolSet) SituationNames() []string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return toolSetSortedKeys(ts.situations)
}

// Resolve evaluates the base directives (no situation overlay). Predicates
// run sequentially in construction order; the first predicate error (or a
// cancelled ctx) aborts resolution.
func (ts *ToolSet) Resolve(ctx context.Context, in ActivationInput) (*ResolvedToolSnapshot, error) {
	ts.mu.RLock()
	activation := toolSetCloneActivation(ts.activation)
	ts.mu.RUnlock()
	return ts.resolveWithActivation(ctx, activation, in)
}

// InferTools is the back-compat alias of Resolve.
func (ts *ToolSet) InferTools(ctx context.Context, in ActivationInput) (*ResolvedToolSnapshot, error) {
	return ts.Resolve(ctx, in)
}

// ResolveSituation resolves a previously defined situation: the situation's
// enabled / disabled / conditional directives override the base directives
// for the ids it mentions; other ids keep the base directive. Unknown
// situation names return an error.
func (ts *ToolSet) ResolveSituation(ctx context.Context, name string, in ActivationInput) (*ResolvedToolSnapshot, error) {
	ts.mu.RLock()
	situation, ok := ts.situations[name]
	activation := toolSetCloneActivation(ts.activation)
	ts.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown situation: %q", name)
	}
	for _, id := range situation.enabled {
		activation[id] = toolSetActivationEntry{kind: toolSetKindStatic, active: true, source: StatusReasonSituation}
	}
	for _, id := range situation.disabled {
		activation[id] = toolSetActivationEntry{kind: toolSetKindStatic, active: false, source: StatusReasonSituation}
	}
	for _, c := range situation.conditional {
		kind := toolSetKindActivateWhen
		if c.mode == SituationModeDeactivateWhen {
			kind = toolSetKindDeactivateWhen
		}
		activation[c.id] = toolSetActivationEntry{kind: kind, predicate: c.predicate, source: StatusReasonSituation}
	}
	return ts.resolveWithActivation(ctx, activation, in)
}

func (ts *ToolSet) resolveWithActivation(ctx context.Context, activation map[string]toolSetActivationEntry, in ActivationInput) (*ResolvedToolSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	snap := &ResolvedToolSnapshot{
		Tools:        []Tool{},
		ActiveTools:  []string{},
		Enabled:      []string{},
		Disabled:     []string{},
		StatusByTool: make(map[string]ToolStatusEntry, len(ts.index.orderedIDs)),
	}
	for i, id := range ts.index.orderedIDs {
		tool := ts.index.orderedTools[i]
		entry, has := activation[id]
		active := true
		if has {
			switch entry.kind {
			case toolSetKindStatic:
				active = entry.active
			default:
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				v, err := entry.predicate(ctx, in)
				if err != nil {
					return nil, fmt.Errorf("tool set: predicate for tool %q: %w", id, err)
				}
				if entry.kind == toolSetKindActivateWhen {
					active = v
				} else {
					active = !v
				}
			}
		}
		snap.StatusByTool[id] = toolSetStatusEntry(active, entry, has)
		if active {
			snap.Tools = append(snap.Tools, tool)
			snap.Enabled = append(snap.Enabled, id)
			if !IsServerTool(tool) {
				snap.ActiveTools = append(snap.ActiveTools, id)
			}
		} else {
			snap.Disabled = append(snap.Disabled, id)
		}
	}
	snap.CallModel = ToolSetCallModelInput{
		Tools:       append([]Tool{}, snap.Tools...),
		ActiveTools: append([]string{}, snap.ActiveTools...),
	}
	return snap, nil
}

func toolSetStatusEntry(active bool, entry toolSetActivationEntry, has bool) ToolStatusEntry {
	if !has {
		return ToolStatusEntry{Enabled: active, Reason: StatusReasonDefault}
	}
	if entry.kind == toolSetKindStatic {
		directive := ActivationDirectiveDeactivate
		if entry.active {
			directive = ActivationDirectiveActivate
		}
		reason := StatusReason(directive)
		if entry.source == StatusReasonSituation {
			reason = StatusReasonSituation
		}
		return ToolStatusEntry{Enabled: active, Reason: reason, Directive: directive}
	}
	directive := ActivationDirectiveActivateWhen
	if entry.kind == toolSetKindDeactivateWhen {
		directive = ActivationDirectiveDeactivateWhen
	}
	reason := StatusReason(directive)
	if entry.source == StatusReasonSituation {
		reason = StatusReasonSituation
	}
	return ToolStatusEntry{Enabled: active, Reason: reason, Directive: directive, Predicate: true}
}

// Clone copies directives and situations into a fresh, independent instance
// that inherits the receiver's mutability.
func (ts *ToolSet) Clone() *ToolSet { return ts.CloneWithMode(ts.mutable) }

// CloneWithMode is Clone with an explicit mutability for the copy
// (upstream `clone({ mutable })`).
func (ts *ToolSet) CloneWithMode(mutable bool) *ToolSet {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	situations := make(map[string]toolSetSituation, len(ts.situations))
	for k, v := range ts.situations {
		situations[k] = v
	}
	return &ToolSet{
		index:      ts.index,
		mutable:    mutable,
		activation: toolSetCloneActivation(ts.activation),
		situations: situations,
	}
}

func toolSetCloneActivation(m map[string]toolSetActivationEntry) map[string]toolSetActivationEntry {
	out := make(map[string]toolSetActivationEntry, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func toolSetSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ─── callModel activeTools semantics ────────────────────────────────────────

// FilterToolsByActive applies CallModelInput.ActiveTools exactly as upstream
// callModel does (src/inner-loop/call-model.ts), before wire conversion AND
// before tools are registered for execution:
//
//   - activeTools == nil: no filtering (all tools kept).
//   - activeTools != nil (including an empty, non-nil slice): client tools are
//     kept only if their ToolName() is in activeTools; server tools are ALWAYS
//     kept (ActiveTools never filters server tools — narrow them via the
//     tools list, e.g. ResolvedToolSnapshot.Tools).
//   - Unknown names in activeTools are silently ignored.
//   - Construction order of tools is preserved.
//   - An empty result (filtered to nothing, or tools empty) collapses to nil
//     so the outbound request omits the `tools` key entirely (never sends
//     `tools: []`) and tool execution is disabled.
//
// The result is the ONLY tool list the engine should see: filtered-out tools
// are neither advertised to the model nor executable (a call to one is an
// unknown-tool call). Derived helpers (e.g. the async `task` tool) must be
// decided from the filtered list.
func FilterToolsByActive(tools []Tool, activeTools []string) []Tool {
	if activeTools == nil {
		if len(tools) == 0 {
			return nil
		}
		return tools
	}
	set := make(map[string]struct{}, len(activeTools))
	for _, n := range activeTools {
		set[n] = struct{}{}
	}
	var out []Tool
	for _, t := range tools {
		if t == nil {
			continue
		}
		if IsServerTool(t) {
			out = append(out, t)
			continue
		}
		if _, ok := set[t.ToolName()]; ok {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FilterToolsByIDs keeps tools whose tool-set id (see ToolSetID) is in ids,
// preserving order (runtime analog of upstream's FilterToolsByIds type).
// Unknown ids are ignored. Unlike FilterToolsByActive, server tools are
// filtered by their stable id too. Returns a non-nil slice.
func FilterToolsByIDs(tools []Tool, ids []string) []Tool {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	out := []Tool{}
	for _, t := range tools {
		if t == nil {
			continue
		}
		if _, ok := set[ToolSetID(t)]; ok {
			out = append(out, t)
		}
	}
	return out
}
