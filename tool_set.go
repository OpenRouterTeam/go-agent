// Tool sets: declarative activate / deactivate / activateWhen /
// deactivateWhen for tools, with state- and context-aware predicates, named
// situations, and exhaustive resolved snapshots.
//
// Port of upstream `@openrouter/agent/tool-set` (packages/agent/src/lib/
// tool-set.ts and tool-set-types.ts), which is itself adapted from
// ai-tool-set v1.0.0 (https://github.com/zirkelc/ai-tool-set/tree/v1.0.0):
//
//	MIT License
//
//	Copyright (c) 2024 Chris
//
//	Permission is hereby granted, free of charge, to any person obtaining a copy
//	of this software and associated documentation files (the "Software"), to deal
//	in the Software without restriction, including without limitation the rights
//	to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
//	copies of the Software, and to permit persons to whom the Software is
//	furnished to do so, subject to the following conditions:
//
//	The above copyright notice and this permission notice shall be included in all
//	copies or substantial portions of the Software.
//
//	THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
//	IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
//	FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
//	AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
//	LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
//	OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
//	SOFTWARE.

package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// Tool-set errors. Every error returned by the tool-set API wraps one of
// these sentinels so callers can match with errors.Is; the message text
// mirrors upstream's thrown Error messages (lower-cased per Go convention).
var (
	// ErrToolSetDuplicateID: two tools in one set resolve to the same id
	// (upstream `Duplicate tool ID: "<id>"`).
	ErrToolSetDuplicateID = errors.New("duplicate tool ID")
	// ErrToolSetUnknownTool: a directive or situation named an id the set
	// does not contain (upstream `Unknown tool: "<id>"`).
	ErrToolSetUnknownTool = errors.New("unknown tool")
	// ErrToolSetUnknownSituation: ResolveSituation was called with a name
	// that DefineSituations never registered (upstream
	// `Unknown situation: "<name>"`).
	ErrToolSetUnknownSituation = errors.New("unknown situation")
	// ErrToolSetMissingPredicate: ActivateWhen/DeactivateWhen was called by
	// name with a nil predicate.
	ErrToolSetMissingPredicate = errors.New("activateWhen/deactivateWhen requires a predicate when called with a name")
	// ErrToolSetSituationDuplicate: a situation lists the same tool more
	// than once across enabled/disabled/conditional.
	ErrToolSetSituationDuplicate = errors.New("situation lists tool more than once")
	// ErrToolSetInvalidConditionalRule: a situation conditional rule has no
	// predicate or an unknown mode.
	ErrToolSetInvalidConditionalRule = errors.New("conditional rule must be a function or { mode, predicate } object")
	// ErrToolSetNilTool: the tools list contains a nil Tool.
	ErrToolSetNilTool = errors.New("tool set: nil tool")
	// ErrServerToolEmptyID mirrors upstream serverTool's
	// `Server tool ID must not be empty`.
	ErrServerToolEmptyID = errors.New("server tool ID must not be empty")
)

// ActivationInput is what every activation predicate receives (upstream
// `ActivationInput<TShared>` = `{ state?: ConversationState; context?: TShared }`).
// A nil State / zero-valued Context corresponds to upstream's omitted field;
// use a pointer or map type for TShared when "absent" must be distinguishable.
type ActivationInput[TShared any] struct {
	State   *ConversationState
	Context TShared
}

// ActivationPredicate decides whether a conditional tool is active (upstream
// `ActivationPredicate<TShared>`).
type ActivationPredicate[TShared any] func(ActivationInput[TShared]) bool

// ActivationMode selects how a situation conditional rule is interpreted.
type ActivationMode string

const (
	// ActivationModeActivateWhen: inactive until the predicate returns true.
	ActivationModeActivateWhen ActivationMode = "activateWhen"
	// ActivationModeDeactivateWhen: active until the predicate returns true.
	ActivationModeDeactivateWhen ActivationMode = "deactivateWhen"
)

// SituationConditionalRule is one conditional entry of a situation (upstream
// `SituationConditionalRule` = predicate | { mode?, predicate }). An empty
// Mode defaults to ActivationModeActivateWhen.
type SituationConditionalRule[TShared any] struct {
	Mode      ActivationMode
	Predicate ActivationPredicate[TShared]
}

// SituationActivateWhen is the Go spelling of upstream's bare-function
// conditional rule shorthand (default mode activateWhen).
func SituationActivateWhen[TShared any](p ActivationPredicate[TShared]) *SituationConditionalRule[TShared] {
	return &SituationConditionalRule[TShared]{Mode: ActivationModeActivateWhen, Predicate: p}
}

// SituationDeactivateWhen builds a `{ mode: 'deactivateWhen', predicate }` rule.
func SituationDeactivateWhen[TShared any](p ActivationPredicate[TShared]) *SituationConditionalRule[TShared] {
	return &SituationConditionalRule[TShared]{Mode: ActivationModeDeactivateWhen, Predicate: p}
}

// SituationConfig is a declarative overlay for one named situation (upstream
// `SituationConfig`). Ids not listed keep the base tool-set partition. A nil
// Conditional value is ignored, like upstream's `undefined` entries.
type SituationConfig[TShared any] struct {
	Enabled     []string
	Disabled    []string
	Conditional map[string]*SituationConditionalRule[TShared]
}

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

// StatusDirective is the last applicable directive for a tool.
type StatusDirective string

const (
	DirectiveActivate       StatusDirective = "activate"
	DirectiveDeactivate     StatusDirective = "deactivate"
	DirectiveActivateWhen   StatusDirective = "activateWhen"
	DirectiveDeactivateWhen StatusDirective = "deactivateWhen"
)

// ToolStatusEntry is one row of the exhaustive StatusByTool map (upstream
// `ToolStatusEntry`). Directive is empty when the tool is still at its
// construction default; Predicate is true when the final state depended on
// evaluating a runtime predicate (upstream omits the key otherwise).
type ToolStatusEntry struct {
	Enabled   bool            `json:"enabled"`
	Reason    StatusReason    `json:"reason"`
	Directive StatusDirective `json:"directive,omitempty"`
	Predicate bool            `json:"predicate,omitempty"`
}

// ToolSetCallModelInput holds exactly the two fields meant to reach CallModel
// (upstream snapshot `.callModel`). Copy them into CallModelInput.Tools and
// CallModelInput.ActiveTools.
type ToolSetCallModelInput struct {
	Tools       []Tool
	ActiveTools []string
}

// ResolvedToolSnapshot is what Resolve / ResolveSituation / InferTools return
// (upstream `ResolvedToolSnapshot`). Slices are always non-nil — in
// particular ActiveTools is an empty (non-nil) slice when no client tool is
// active, which CallModel must treat as "filter every client tool out",
// not "no filter".
type ResolvedToolSnapshot struct {
	// Active tools only (client + server), construction order preserved.
	Tools []Tool
	// Active client tool names only (CallModel ActiveTools wire format).
	// Server tool ids are omitted.
	ActiveTools []string
	// Spread-safe CallModel input; snapshot metadata intentionally excluded.
	CallModel ToolSetCallModelInput
	// Ids that resolved active (client + server), construction order.
	Enabled []string
	// Ids that resolved inactive (client + server), construction order.
	Disabled []string
	// Exhaustive id -> status; every id of the set is present.
	StatusByTool map[string]ToolStatusEntry
}

// ToolSetConfig configures CreateToolSet (upstream `{ tools, mutable? }`).
type ToolSetConfig struct {
	Tools []Tool
	// Mutable makes mutators update the receiver in place and return it.
	// Default false: every mutator returns a new, independent *ToolSet.
	Mutable bool
}

type activationKind int

const (
	activationStatic activationKind = iota
	activationActivateWhen
	activationDeactivateWhen
)

type activationSource int

const (
	sourceDirective activationSource = iota // activate/deactivate/activateWhen/deactivateWhen
	sourceSituation
)

type activationEntry[TShared any] struct {
	kind      activationKind
	active    bool // static only
	predicate ActivationPredicate[TShared]
	source    activationSource
}

type situationConditional[TShared any] struct {
	id        string
	kind      activationKind
	predicate ActivationPredicate[TShared]
}

type situationRuntime[TShared any] struct {
	enabled     []string
	disabled    []string
	conditional []situationConditional[TShared]
}

type indexedTools struct {
	orderedTools []Tool
	orderedIDs   []string
	toolByID     map[string]Tool
}

// ToolSet is an immutable-by-default set of tools with per-tool activation
// directives and optional named situations (upstream `ToolSet`). Upstream's
// compile-time partition tracking (P / Sit generics) has no Go equivalent;
// the runtime snapshot is exact. Safe for concurrent use.
type ToolSet[TShared any] struct {
	index   *indexedTools
	mutable bool

	mu         sync.RWMutex
	activation map[string]activationEntry[TShared]
	situations map[string]situationRuntime[TShared]
}

// serverToolIdentity is implemented by server tools that carry an explicit
// tool-set id (see NewServerToolWithID).
type serverToolIdentity interface {
	ServerToolID() string
}

type serverToolWithID struct {
	Tool
	id string
}

func (s serverToolWithID) ServerToolID() string { return s.id }

// NewServerToolWithID is NewServerTool plus upstream's
// `serverTool(config, { id })` option: it overrides the tool-set id (default
// `server:<config type>`), e.g. when two server tools of the same type need
// distinct activation ids. An empty id is rejected with ErrServerToolEmptyID.
func NewServerToolWithID(config ServerToolConfig, id string) (Tool, error) {
	if id == "" {
		return nil, ErrServerToolEmptyID
	}
	return serverToolWithID{Tool: NewServerTool(config), id: id}, nil
}

// ToolSetID returns the id a tool set addresses tool by (upstream internal
// `toolId`): the function name (ToolName) for client tools; for server tools
// an explicit id when present (NewServerToolWithID or any server Tool
// implementing `ServerToolID() string`), otherwise `server:<config type>`,
// e.g. "server:web_search_2025_08_26". ServerToolConfig.Name is not used.
func ToolSetID(t Tool) string {
	if t == nil {
		return ""
	}
	if !IsServerTool(t) {
		return t.ToolName()
	}
	if ider, ok := t.(serverToolIdentity); ok {
		if id := ider.ServerToolID(); id != "" {
			return id
		}
	}
	return "server:" + serverToolType(t)
}

// serverToolType returns the wire `type` of a server tool's API union.
func serverToolType(t Tool) string {
	api := t.ToAPITool()
	if api.Type != "" {
		return string(api.Type)
	}
	// Hand-built unions may omit the discriminator; read it off the wire shape.
	b, err := json.Marshal(api)
	if err != nil {
		return ""
	}
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(b, &probe) != nil {
		return ""
	}
	return probe.Type
}

func indexTools(tools []Tool) (*indexedTools, error) {
	idx := &indexedTools{
		orderedTools: append([]Tool(nil), tools...),
		orderedIDs:   make([]string, 0, len(tools)),
		toolByID:     make(map[string]Tool, len(tools)),
	}
	for i, t := range tools {
		if t == nil {
			return nil, fmt.Errorf("%w at index %d", ErrToolSetNilTool, i)
		}
		id := ToolSetID(t)
		if _, dup := idx.toolByID[id]; dup {
			return nil, fmt.Errorf("%w: %q", ErrToolSetDuplicateID, id)
		}
		idx.toolByID[id] = t
		idx.orderedIDs = append(idx.orderedIDs, id)
	}
	return idx, nil
}

// CreateToolSet constructs a ToolSet (upstream `createToolSet`). Every tool
// starts active. Returns ErrToolSetDuplicateID when two tools share an id.
// TShared is the predicate context type (upstream's `TShared` generic,
// default `Record<string, unknown>` ≈ map[string]any).
func CreateToolSet[TShared any](config ToolSetConfig) (*ToolSet[TShared], error) {
	idx, err := indexTools(config.Tools)
	if err != nil {
		return nil, err
	}
	return &ToolSet[TShared]{
		index:      idx,
		mutable:    config.Mutable,
		activation: map[string]activationEntry[TShared]{},
		situations: map[string]situationRuntime[TShared]{},
	}, nil
}

// Tools returns every tool in construction order, regardless of activation.
func (s *ToolSet[TShared]) Tools() []Tool {
	return append([]Tool(nil), s.index.orderedTools...)
}

// Mutable reports whether mutators modify this instance in place.
func (s *ToolSet[TShared]) Mutable() bool { return s.mutable }

func (s *ToolSet[TShared]) assertKnown(id string) error {
	if _, ok := s.index.toolByID[id]; !ok {
		return fmt.Errorf("%w: %q", ErrToolSetUnknownTool, id)
	}
	return nil
}

func (s *ToolSet[TShared]) withPartitionMutation(mutate func(map[string]activationEntry[TShared])) *ToolSet[TShared] {
	if s.mutable {
		s.mu.Lock()
		mutate(s.activation)
		s.mu.Unlock()
		return s
	}
	s.mu.RLock()
	next := cloneMap(s.activation)
	situations := s.situations // immutable instances never mutate this map
	s.mu.RUnlock()
	mutate(next)
	return &ToolSet[TShared]{index: s.index, mutable: false, activation: next, situations: situations}
}

func cloneMap[K comparable, V any](m map[K]V) map[K]V {
	out := make(map[K]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Activate statically turns the named tools on (upstream `activate`). Every
// name is validated before anything is applied; an unknown name returns
// ErrToolSetUnknownTool and leaves the receiver untouched.
func (s *ToolSet[TShared]) Activate(names ...string) (*ToolSet[TShared], error) {
	return s.setStatic(names, true)
}

// Deactivate statically turns the named tools off (upstream `deactivate`).
func (s *ToolSet[TShared]) Deactivate(names ...string) (*ToolSet[TShared], error) {
	return s.setStatic(names, false)
}

func (s *ToolSet[TShared]) setStatic(names []string, active bool) (*ToolSet[TShared], error) {
	for _, n := range names {
		if err := s.assertKnown(n); err != nil {
			return nil, err
		}
	}
	return s.withPartitionMutation(func(a map[string]activationEntry[TShared]) {
		for _, n := range names {
			a[n] = activationEntry[TShared]{kind: activationStatic, active: active, source: sourceDirective}
		}
	}), nil
}

// ActivateWhen makes a tool inactive unless predicate returns true
// (upstream `activateWhen(name, predicate)`).
func (s *ToolSet[TShared]) ActivateWhen(name string, predicate ActivationPredicate[TShared]) (*ToolSet[TShared], error) {
	return s.setConditionalByName(name, predicate, activationActivateWhen)
}

// ActivateWhenMap is upstream's `activateWhen({ name: predicate, ... })`
// overload. Nil predicates are skipped; every remaining name is validated
// before anything is applied.
func (s *ToolSet[TShared]) ActivateWhenMap(predicates map[string]ActivationPredicate[TShared]) (*ToolSet[TShared], error) {
	return s.setConditionalMap(predicates, activationActivateWhen)
}

// DeactivateWhen makes a tool active unless predicate returns true
// (upstream `deactivateWhen(name, predicate)`).
func (s *ToolSet[TShared]) DeactivateWhen(name string, predicate ActivationPredicate[TShared]) (*ToolSet[TShared], error) {
	return s.setConditionalByName(name, predicate, activationDeactivateWhen)
}

// DeactivateWhenMap is upstream's `deactivateWhen({ name: predicate, ... })`.
func (s *ToolSet[TShared]) DeactivateWhenMap(predicates map[string]ActivationPredicate[TShared]) (*ToolSet[TShared], error) {
	return s.setConditionalMap(predicates, activationDeactivateWhen)
}

type namedPredicate[TShared any] struct {
	name      string
	predicate ActivationPredicate[TShared]
}

func (s *ToolSet[TShared]) setConditionalByName(name string, predicate ActivationPredicate[TShared], kind activationKind) (*ToolSet[TShared], error) {
	// Upstream checks the predicate before the name.
	if predicate == nil {
		return nil, ErrToolSetMissingPredicate
	}
	if err := s.assertKnown(name); err != nil {
		return nil, err
	}
	return s.applyConditional([]namedPredicate[TShared]{{name, predicate}}, kind), nil
}

func (s *ToolSet[TShared]) setConditionalMap(predicates map[string]ActivationPredicate[TShared], kind activationKind) (*ToolSet[TShared], error) {
	entries := make([]namedPredicate[TShared], 0, len(predicates))
	for _, name := range sortedKeys(predicates) {
		if p := predicates[name]; p != nil {
			entries = append(entries, namedPredicate[TShared]{name, p})
		}
	}
	for _, e := range entries {
		if err := s.assertKnown(e.name); err != nil {
			return nil, err
		}
	}
	return s.applyConditional(entries, kind), nil
}

func (s *ToolSet[TShared]) applyConditional(entries []namedPredicate[TShared], kind activationKind) *ToolSet[TShared] {
	return s.withPartitionMutation(func(a map[string]activationEntry[TShared]) {
		for _, e := range entries {
			a[e.name] = activationEntry[TShared]{kind: kind, predicate: e.predicate, source: sourceDirective}
		}
	})
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// DefineSituations registers named declarative situations (upstream
// `defineSituations`). Each situation overlays the base partition; ids it
// does not mention keep the base directives. Replaces any previously defined
// situations. Validation (unknown ids, an id listed more than once across
// enabled/disabled/conditional, malformed conditional rules) happens here;
// on error the receiver is untouched. Go maps are unordered, so situations
// and conditional ids are validated in sorted key order.
func (s *ToolSet[TShared]) DefineSituations(situations map[string]SituationConfig[TShared]) (*ToolSet[TShared], error) {
	next := make(map[string]situationRuntime[TShared], len(situations))

	for _, name := range sortedKeys(situations) {
		cfg := situations[name]
		condIDs := make([]string, 0, len(cfg.Conditional))
		for _, id := range sortedKeys(cfg.Conditional) {
			if cfg.Conditional[id] != nil {
				condIDs = append(condIDs, id)
			}
		}

		seen := map[string]struct{}{}
		record := func(id string) error {
			if err := s.assertKnown(id); err != nil {
				return err
			}
			if _, dup := seen[id]; dup {
				return fmt.Errorf("situation %q lists tool %q more than once (across enabled/disabled/conditional): %w", name, id, ErrToolSetSituationDuplicate)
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
		for _, id := range condIDs {
			if err := record(id); err != nil {
				return nil, err
			}
		}

		rt := situationRuntime[TShared]{
			enabled:  append([]string{}, cfg.Enabled...),
			disabled: append([]string{}, cfg.Disabled...),
		}
		for _, id := range condIDs {
			rule := cfg.Conditional[id]
			var kind activationKind
			switch rule.Mode {
			case "", ActivationModeActivateWhen:
				kind = activationActivateWhen
			case ActivationModeDeactivateWhen:
				kind = activationDeactivateWhen
			default:
				return nil, invalidRuleErr(name, id)
			}
			if rule.Predicate == nil {
				return nil, invalidRuleErr(name, id)
			}
			rt.conditional = append(rt.conditional, situationConditional[TShared]{id: id, kind: kind, predicate: rule.Predicate})
		}
		next[name] = rt
	}

	if s.mutable {
		s.mu.Lock()
		s.situations = next
		s.mu.Unlock()
		return s, nil
	}
	s.mu.RLock()
	activation := cloneMap(s.activation)
	s.mu.RUnlock()
	return &ToolSet[TShared]{index: s.index, mutable: false, activation: activation, situations: next}, nil
}

func invalidRuleErr(situation, id string) error {
	return fmt.Errorf("situation %q: conditional rule for tool %q must be a function or { mode, predicate } object: %w", situation, id, ErrToolSetInvalidConditionalRule)
}

// Resolve evaluates the base partition (no situation overlay) against input
// (upstream `resolve(input?)`; pass the zero ActivationInput for none).
// Predicates run synchronously, in construction order of their tools.
//
// Like upstream, each tool's directive is read from the live activation
// state just before it is evaluated, so a predicate that mutates a mutable
// set affects tools evaluated after it within the same Resolve. The lock is
// never held while a predicate runs.
func (s *ToolSet[TShared]) Resolve(input ActivationInput[TShared]) ResolvedToolSnapshot {
	return s.resolveWith(func(id string) (activationEntry[TShared], bool) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		e, ok := s.activation[id]
		return e, ok
	}, input)
}

// InferTools is upstream's back-compat alias of Resolve. Only the Tools and
// ActiveTools fields (or .CallModel) are meant to reach CallModel.
func (s *ToolSet[TShared]) InferTools(input ActivationInput[TShared]) ResolvedToolSnapshot {
	return s.Resolve(input)
}

// ResolveSituation resolves a previously defined situation overlaid on the
// base partition (upstream `resolveSituation(name, input?)`). Returns
// ErrToolSetUnknownSituation for an unregistered name.
func (s *ToolSet[TShared]) ResolveSituation(name string, input ActivationInput[TShared]) (ResolvedToolSnapshot, error) {
	s.mu.RLock()
	situation, ok := s.situations[name]
	activation := cloneMap(s.activation)
	s.mu.RUnlock()
	if !ok {
		return ResolvedToolSnapshot{}, fmt.Errorf("%w: %q", ErrToolSetUnknownSituation, name)
	}
	for _, id := range situation.enabled {
		activation[id] = activationEntry[TShared]{kind: activationStatic, active: true, source: sourceSituation}
	}
	for _, id := range situation.disabled {
		activation[id] = activationEntry[TShared]{kind: activationStatic, active: false, source: sourceSituation}
	}
	for _, c := range situation.conditional {
		activation[c.id] = activationEntry[TShared]{kind: c.kind, predicate: c.predicate, source: sourceSituation}
	}
	return s.resolveWith(func(id string) (activationEntry[TShared], bool) {
		e, ok := activation[id]
		return e, ok
	}, input), nil
}

func (s *ToolSet[TShared]) resolveWith(lookup func(string) (activationEntry[TShared], bool), input ActivationInput[TShared]) ResolvedToolSnapshot {
	snap := ResolvedToolSnapshot{
		Tools:        []Tool{},
		ActiveTools:  []string{},
		Enabled:      []string{},
		Disabled:     []string{},
		StatusByTool: make(map[string]ToolStatusEntry, len(s.index.orderedIDs)),
	}
	for _, id := range s.index.orderedIDs {
		t := s.index.toolByID[id]
		entry, has := lookup(id)
		active := evaluateActivation(entry, has, input)
		snap.StatusByTool[id] = toStatusEntry(active, entry, has)
		if active {
			snap.Tools = append(snap.Tools, t)
			snap.Enabled = append(snap.Enabled, id)
			if !IsServerTool(t) {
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
	return snap
}

func evaluateActivation[TShared any](entry activationEntry[TShared], has bool, input ActivationInput[TShared]) bool {
	if !has {
		return true
	}
	switch entry.kind {
	case activationStatic:
		return entry.active
	case activationActivateWhen:
		return entry.predicate(input)
	default:
		return !entry.predicate(input)
	}
}

func toStatusEntry[TShared any](active bool, entry activationEntry[TShared], has bool) ToolStatusEntry {
	if !has {
		return ToolStatusEntry{Enabled: active, Reason: StatusReasonDefault}
	}
	if entry.kind == activationStatic {
		directive := DirectiveDeactivate
		if entry.active {
			directive = DirectiveActivate
		}
		reason := StatusReason(directive)
		if entry.source == sourceSituation {
			reason = StatusReasonSituation
		}
		return ToolStatusEntry{Enabled: active, Reason: reason, Directive: directive}
	}
	directive := DirectiveActivateWhen
	if entry.kind == activationDeactivateWhen {
		directive = DirectiveDeactivateWhen
	}
	reason := StatusReason(directive)
	if entry.source == sourceSituation {
		reason = StatusReasonSituation
	}
	return ToolStatusEntry{Enabled: active, Reason: reason, Directive: directive, Predicate: true}
}

// Clone copies state into a fresh, independent instance with the same
// mutability (upstream `clone()`).
func (s *ToolSet[TShared]) Clone() *ToolSet[TShared] {
	return s.CloneWithMutable(s.mutable)
}

// CloneWithMutable copies state into a fresh, independent instance with the
// given mutability (upstream `clone({ mutable })`).
func (s *ToolSet[TShared]) CloneWithMutable(mutable bool) *ToolSet[TShared] {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &ToolSet[TShared]{
		index:      s.index,
		mutable:    mutable,
		activation: cloneMap(s.activation),
		situations: cloneMap(s.situations),
	}
}
