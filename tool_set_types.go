package agent

import "context"

// ToolSetPredicateInput is the information available to a ToolSetPredicate.
// Both fields are optional: they are nil when the caller resolves a ToolSet
// without supplying them.
type ToolSetPredicateInput struct {
	State   *ConversationState
	Context map[string]any
}

// ToolSetPredicate decides, at resolve time, whether a conditional directive
// applies. An error aborts the resolution and is returned to the caller.
type ToolSetPredicate func(context.Context, ToolSetPredicateInput) (bool, error)

// ToolDirective names the kind of directive that last targeted a tool.
type ToolDirective string

const (
	ToolDirectiveActivate       ToolDirective = "activate"
	ToolDirectiveDeactivate     ToolDirective = "deactivate"
	ToolDirectiveActivateWhen   ToolDirective = "activateWhen"
	ToolDirectiveDeactivateWhen ToolDirective = "deactivateWhen"
)

// ToolStatusReason explains why a tool resolved to its state.
type ToolStatusReason string

const (
	ToolStatusReasonDefault        ToolStatusReason = "default"
	ToolStatusReasonActivate       ToolStatusReason = "activate"
	ToolStatusReasonDeactivate     ToolStatusReason = "deactivate"
	ToolStatusReasonActivateWhen   ToolStatusReason = "activateWhen"
	ToolStatusReasonDeactivateWhen ToolStatusReason = "deactivateWhen"
	ToolStatusReasonSituation      ToolStatusReason = "situation"
)

// ToolStatusEntry is the resolved state of one tool.
type ToolStatusEntry struct {
	Enabled bool             `json:"enabled"`
	Reason  ToolStatusReason `json:"reason"`
	// Directive is the last directive applied to the tool, or empty when the
	// tool is still at its construction default.
	Directive ToolDirective `json:"directive,omitempty"`
	// Predicate is true when the state came from evaluating a predicate.
	Predicate bool `json:"predicate,omitempty"`
}

// SituationConditionalRule makes a tool conditional within a situation.
type SituationConditionalRule struct {
	// Mode is ToolDirectiveActivateWhen (the default when empty) or
	// ToolDirectiveDeactivateWhen.
	Mode ToolDirective
	// Predicate is required.
	Predicate ToolSetPredicate
}

// SituationConfig is a declarative overlay for one named situation. Tools it
// does not mention keep the state declared on the ToolSet itself. A tool may
// be listed at most once across all three fields.
type SituationConfig struct {
	Enabled  []string
	Disabled []string
	// Conditional maps tool IDs to rules. Nil rules are ignored.
	Conditional map[string]*SituationConditionalRule
}

// ResolvedToolSnapshot is the outcome of resolving a ToolSet. All slices are in
// construction order and non-nil. Use Apply to hand the result to CallModel.
type ResolvedToolSnapshot struct {
	// Tools holds the active tools, both client and server.
	Tools []Tool
	// ActiveTools holds the names of the active client tools. Server tools are
	// omitted, matching CallModelInput.ActiveTools.
	ActiveTools []string
	// Enabled and Disabled partition every tool ID, client and server.
	Enabled  []string
	Disabled []string
	// StatusByTool has an entry for every tool ID.
	StatusByTool map[string]ToolStatusEntry
}

// Apply returns input with Tools and ActiveTools replaced by the snapshot's.
// It is the equivalent of spreading upstream's `snapshot.callModel`.
//
// ActiveTools is always non-nil in the returned input, because nil means "no
// filter" there while an empty slice means "no client tools".
func (r *ResolvedToolSnapshot) Apply(input CallModelInput) CallModelInput {
	input.Tools = append(make([]Tool, 0, len(r.Tools)), r.Tools...)
	input.ActiveTools = append(make([]string, 0, len(r.ActiveTools)), r.ActiveTools...)
	return input
}
