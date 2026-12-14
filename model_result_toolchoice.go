package agent

import (
	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// toolChoicePolicy implements forced tool_choice relaxation (upstream #100):
// a forced choice (`required`, a specific tool, or allowed_tools with mode
// `required`) that has produced a tool call is relaxed to `auto` on later
// turns of the same logical run — including turns resumed after approval,
// HITL, client-tool, or async-tool pauses — so the model can answer in text
// instead of being forced to call tools until the step budget runs out. A
// changed forced value re-arms; an unforced dispatch clears the consumed key.
type toolChoicePolicy struct {
	configured        *components.OpenAIResponsesToolChoiceUnion
	configuredKey     string // "" = not forced
	activeConsumedKey string
	preparedEffective *components.OpenAIResponsesToolChoiceUnion
	prepared          *toolChoiceCommit
	dispatchedCaller  bool
	dispatched        *toolChoiceCommit
}

type toolChoiceCommit struct {
	clear bool
	key   string
}

func isForcedToolChoice(choice *components.OpenAIResponsesToolChoiceUnion) bool {
	if choice == nil {
		return false
	}
	switch {
	case choice.OpenAIResponsesToolChoiceAuto != nil, choice.OpenAIResponsesToolChoiceNone != nil:
		return false
	case choice.OpenAIResponsesToolChoiceRequired != nil:
		return true
	case choice.ToolChoiceAllowed != nil:
		return choice.ToolChoiceAllowed.Mode.ModeRequired != nil
	}
	return true
}

// forcedToolChoiceKey is the canonical identity of a forced choice; "" means
// tools are not forced.
func forcedToolChoiceKey(choice *components.OpenAIResponsesToolChoiceUnion) string {
	if !isForcedToolChoice(choice) {
		return ""
	}
	key, err := CanonicalizeKeyMaterial(choice)
	if err != nil || key == "" {
		return "forced"
	}
	return key
}

// relaxForcedToolChoice: required → auto; a specific tool → auto;
// allowed_tools{mode: required} → the same set with mode auto.
func relaxForcedToolChoice(choice *components.OpenAIResponsesToolChoiceUnion) *components.OpenAIResponsesToolChoiceUnion {
	if !isForcedToolChoice(choice) {
		return choice
	}
	if choice.ToolChoiceAllowed != nil {
		allowed := *choice.ToolChoiceAllowed
		allowed.Mode = components.CreateModeModeAuto(components.ModeAutoAuto)
		relaxed := components.CreateOpenAIResponsesToolChoiceUnionToolChoiceAllowed(allowed)
		return &relaxed
	}
	auto := components.CreateOpenAIResponsesToolChoiceUnionOpenAIResponsesToolChoiceAuto(components.OpenAIResponsesToolChoiceAutoAuto)
	return &auto
}

// applyResolved records the freshly resolved caller choice, then derives
// the wire choice.
func (p *toolChoicePolicy) applyResolved(req components.ResponsesRequest) components.ResponsesRequest {
	p.configured = req.ToolChoice
	p.configuredKey = forcedToolChoiceKey(req.ToolChoice)
	if p.configuredKey == "" {
		if p.activeConsumedKey == "" {
			p.prepared = nil
		} else {
			p.prepared = &toolChoiceCommit{clear: true}
		}
	} else if p.configuredKey == p.activeConsumedKey {
		p.prepared = nil
	} else {
		p.prepared = &toolChoiceCommit{key: p.configuredKey}
	}
	return p.apply(req)
}

// apply derives the caller-configured choice for the active logical run.
func (p *toolChoicePolicy) apply(req components.ResponsesRequest) components.ResponsesRequest {
	choice := p.configured
	if p.configuredKey != "" && p.configuredKey == p.activeConsumedKey {
		choice = relaxForcedToolChoice(p.configured)
	}
	p.preparedEffective = choice
	req.ToolChoice = choice
	return req
}

func toolChoiceIdentity(choice *components.OpenAIResponsesToolChoiceUnion) string {
	if choice == nil {
		return "null"
	}
	key, err := CanonicalizeKeyMaterial(choice)
	if err != nil {
		return ""
	}
	return key
}

// beginDispatch binds the prepared caller transition to the actual wire
// request; engine-owned overrides (none, a forced advisor) cannot commit.
func (p *toolChoicePolicy) beginDispatch(actual *components.OpenAIResponsesToolChoiceUnion) {
	p.dispatchedCaller = toolChoiceIdentity(actual) == toolChoiceIdentity(p.preparedEffective)
	if p.dispatchedCaller {
		p.dispatched = p.prepared
	} else {
		p.dispatched = nil
	}
}

// commitDispatch commits after the response materialized: a forced choice
// is consumed only when that response called a tool.
func (p *toolChoicePolicy) commitDispatch(hasToolCalls bool) {
	callerDispatched := p.dispatchedCaller
	commit := p.dispatched
	p.dispatchedCaller = false
	p.dispatched = nil
	if !callerDispatched {
		return
	}
	p.prepared = nil
	if commit == nil {
		return
	}
	if commit.clear {
		p.activeConsumedKey = ""
	} else if hasToolCalls {
		p.activeConsumedKey = commit.key
	}
}

// reset clears all policy state for a terminal run exit.
func (p *toolChoicePolicy) reset() {
	*p = toolChoicePolicy{}
}
