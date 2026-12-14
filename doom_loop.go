package agent

// Doom-loop detection for the tool-execution loop. Port of upstream
// src/lib/doom-loop.ts.
//
// A "doom loop" is a run that stops making progress while continuing to
// spend: the model re-issues the same tool call with identical arguments
// (including repeated empty calls and repeated unparseable calls), or emits
// the same text tokens over and over. This file provides the deterministic
// detection primitives; the engine wires them into the loop behind the
// doomLoop option.
//
// Design principles (see upstream for the full rationale):
//
//   - Deterministic: every verdict is a pure function of the recorded
//     sequence of tool calls / assistant texts.
//   - Cross-port fingerprints: key material is canonicalized per RFC 8785
//     (JCS) and hashed with SHA-256 over the UTF-8 bytes. The shared vector
//     file testdata/doom-loop-fingerprints.json is the conformance contract.
//   - Tool-declared identity via ToolLoopKey.
//   - Round-scoped streaks: N identical calls fanned out in ONE round count
//     once. A round's identity for one tool is the *set* of fingerprints it
//     was called with; declare a round's complete set (DeclareRound) before
//     scoring any of its calls.
//   - Graduated response: observe → steer → escalate → block → stop.
//   - Never the cause of failure: internal errors degrade to a fallback
//     identity or skip detection; they never crash the run.
//
// Go-specific representation notes:
//
//   - Ladder thresholds are *int: nil = use the default, a value <= 0 =
//     disabled (upstream `false`). Upstream maps non-positive numbers to the
//     default; Go has no `false`, so non-positive means disabled here. Use
//     DoomLoopThreshold / DoomLoopRungDisabled for readability.
//   - Resolved ladders use plain ints with 0 meaning "disabled".
//   - Hashing is synchronous (upstream is Promise-based via WebCrypto).
//   - Warnings upstream logs via console.warn are returned from
//     ResolveDoomLoopOption and logged with log.Printf by the monitor.

import (
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

//#region Public Types

// DoomLoopAction is an escalation action, weakest to strongest:
//
//   - observe  — emit the DoomLoopDetected hook only.
//   - steer    — inject a corrective user message before the next model turn;
//     the call still runs.
//   - escalate — one-turn model swap and/or forced openrouter:advisor consult,
//     bounded by escalation.maxEscalations. The call still runs.
//   - block    — refuse the tool call and synthesize an error
//     function_call_output.
//   - stop     — halt the run before the next model request
//     (SessionEnd reason "doom_loop").
type DoomLoopAction string

const (
	DoomLoopActionObserve  DoomLoopAction = "observe"
	DoomLoopActionSteer    DoomLoopAction = "steer"
	DoomLoopActionEscalate DoomLoopAction = "escalate"
	DoomLoopActionBlock    DoomLoopAction = "block"
	DoomLoopActionStop     DoomLoopAction = "stop"
)

// Strength orders actions weakest (0) → strongest (4); -1 for unknown.
func (a DoomLoopAction) Strength() int {
	switch a {
	case DoomLoopActionObserve:
		return 0
	case DoomLoopActionSteer:
		return 1
	case DoomLoopActionEscalate:
		return 2
	case DoomLoopActionBlock:
		return 3
	case DoomLoopActionStop:
		return 4
	}
	return -1
}

// DoomLoopDetectorKind names the detector that produced a verdict.
type DoomLoopDetectorKind string

const (
	DoomLoopDetectorToolFingerprint       DoomLoopDetectorKind = "tool-fingerprint"
	DoomLoopDetectorServerToolFingerprint DoomLoopDetectorKind = "server-tool-fingerprint"
	DoomLoopDetectorTextRepetition        DoomLoopDetectorKind = "text-repetition"
	DoomLoopDetectorTextStreak            DoomLoopDetectorKind = "text-streak"
)

// DoomLoopVerdict is a doom-loop detection event.
//
// Streak is the repetition count that crossed a ladder threshold: for
// fingerprint detectors the number of consecutive rounds in which that tool
// was called with the same fingerprint set (or the per-call count, whichever
// is larger); for text-repetition the number of consecutive repeats of a
// token block within one response; for text-streak the number of consecutive
// steps with identical assistant text.
type DoomLoopVerdict struct {
	Detector DoomLoopDetectorKind `json:"detector"`
	Action   DoomLoopAction       `json:"action"`
	Streak   int                  `json:"streak"`
	// Fingerprint is the deterministic fingerprint of the repeated unit.
	Fingerprint string `json:"fingerprint"`
	// ToolName is present for fingerprint verdicts.
	ToolName string `json:"toolName,omitempty"`
	// Message is used verbatim for block outputs and steer messages.
	Message string `json:"message"`
}

// DoomLoopCallRecord is the result of recording one tool call.
//
// DuplicateInRound is true when the same (toolName, fingerprint) was already
// recorded in this round — the streak did NOT increment and the caller
// should reuse the decision it applied for the first occurrence.
type DoomLoopCallRecord struct {
	Fingerprint      string           `json:"fingerprint"`
	Streak           int              `json:"streak"`
	DuplicateInRound bool             `json:"duplicateInRound"`
	Verdict          *DoomLoopVerdict `json:"verdict,omitempty"`
}

// DoomLoopLadder holds streak thresholds per action. nil = default; a value
// <= 0 disables the rung (upstream `false`). When several rungs are crossed
// the strongest wins. Thresholds compare with >=.
type DoomLoopLadder struct {
	Observe  *int `json:"observe,omitempty"`
	Steer    *int `json:"steer,omitempty"`
	Escalate *int `json:"escalate,omitempty"`
	Block    *int `json:"block,omitempty"`
	Stop     *int `json:"stop,omitempty"`
}

// DoomLoopThreshold returns a pointer to n, for DoomLoopLadder literals.
func DoomLoopThreshold(n int) *int { return &n }

// DoomLoopRungDisabled returns a threshold that disables a ladder rung
// (upstream `false`).
func DoomLoopRungDisabled() *int { n := 0; return &n }

// ResolvedDoomLoopLadder is a fully-resolved ladder. A threshold of 0 means
// the rung is disabled.
type ResolvedDoomLoopLadder struct {
	Observe  int `json:"observe"`
	Steer    int `json:"steer"`
	Escalate int `json:"escalate"`
	Block    int `json:"block"`
	Stop     int `json:"stop"`
}

// DoomLoopEscalationConfig configures the escalate rung. At least one of
// Model / Advisor must be set for the rung to do anything.
type DoomLoopEscalationConfig struct {
	// Model is the slug to run the NEXT turn on (one request only).
	Model string `json:"model,omitempty"`
	// Advisor forces an openrouter:advisor consult on the next turn:
	// nil/false = none, true = defaults, map[string]any = advisor parameters
	// (missing instructions/forwardTranscript filled by the engine).
	Advisor any `json:"advisor,omitempty"`
	// MaxEscalations caps escalations per run; <= 0 = DefaultMaxEscalations.
	MaxEscalations int `json:"maxEscalations,omitempty"`
}

// DoomLoopTextOptions tunes within-response / cross-step text detection.
// Zero numeric fields use defaults; Enabled nil = true.
type DoomLoopTextOptions struct {
	// Enabled is the master switch for both text detectors. Default true.
	Enabled *bool `json:"enabled,omitempty"`
	// MaxPeriodTokens: longest repeating token block searched. Default 16.
	MaxPeriodTokens int `json:"maxPeriodTokens,omitempty"`
	// MinRepeats: minimum consecutive repeats. Default 4.
	MinRepeats int `json:"minRepeats,omitempty"`
	// MinCoveredTokens: minimum total tokens covered. Default 12.
	MinCoveredTokens int `json:"minCoveredTokens,omitempty"`
	// MaxWindowTokens: only the trailing N tokens are scanned. Default 400.
	MaxWindowTokens int `json:"maxWindowTokens,omitempty"`
}

// ResolvedDoomLoopTextOptions is the fully-resolved text configuration.
type ResolvedDoomLoopTextOptions struct {
	Enabled          bool `json:"enabled"`
	MaxPeriodTokens  int  `json:"maxPeriodTokens"`
	MinRepeats       int  `json:"minRepeats"`
	MinCoveredTokens int  `json:"minCoveredTokens"`
	MaxWindowTokens  int  `json:"maxWindowTokens"`
}

// DoomLoopConfig configures doom-loop detection (upstream DoomLoopConfig).
// Passing `true` to ResolveDoomLoopOption uses all defaults.
type DoomLoopConfig struct {
	Ladder *DoomLoopLadder `json:"ladder,omitempty"`
	// Text: nil = defaults (on). Set Enabled=false to disable (upstream
	// `text: false`).
	Text *DoomLoopTextOptions `json:"text,omitempty"`
	// Escalation: recovery behavior for the escalate rung. Off unless set.
	Escalation *DoomLoopEscalationConfig `json:"escalation,omitempty"`
}

// DoomLoopStreak is a consecutive-repetition counter for one identity.
type DoomLoopStreak struct {
	Fingerprint string `json:"fingerprint"`
	Streak      int    `json:"streak"`
	// RoundFingerprints is the full fingerprint set of the tool's last round,
	// present only when that round had more than one distinct call.
	RoundFingerprints []string `json:"roundFingerprints,omitempty"`
	// CallStreaks holds per-call streaks for the tool's last round
	// (fingerprint → consecutive rounds). Omitted when reconstructible.
	CallStreaks map[string]int `json:"callStreaks,omitempty"`
}

// DoomLoopSerializedState is the plain-JSON detector state persisted inside
// ConversationState.DoomLoop.
type DoomLoopSerializedState struct {
	// Tools holds per-tool streaks keyed by tool name.
	Tools map[string]DoomLoopStreak `json:"tools"`
	// Text is the cross-step assistant-text streak.
	Text *DoomLoopStreak `json:"text,omitempty"`
	// StopVerdict is the verdict that condemned this run (engine-owned).
	StopVerdict *DoomLoopVerdict `json:"stopVerdict,omitempty"`
	// PendingSteer is steer guidance queued but not yet injected (engine-owned).
	PendingSteer []string `json:"pendingSteer,omitempty"`
	// EscalationsUsed counts consumed escalations against maxEscalations.
	EscalationsUsed int `json:"escalationsUsed,omitempty"`
}

// DoomLoopDetectedPayload mirrors upstream's DoomLoopDetected hook payload.
type DoomLoopDetectedPayload struct {
	Detector    DoomLoopDetectorKind `json:"detector"`
	Action      DoomLoopAction       `json:"action"`
	Streak      int                  `json:"streak"`
	Fingerprint string               `json:"fingerprint"`
	// ToolName is present for tool-fingerprint verdicts.
	ToolName string `json:"toolName,omitempty"`
	// ToolInput is present for tool-fingerprint verdicts: the call's arguments.
	ToolInput map[string]any `json:"toolInput,omitempty"`
	Message   string         `json:"message"`
}

// DoomLoopDetectedResult mirrors upstream's DoomLoopDetected hook result.
//
// OverrideAction ("" = no override) replaces the engine's resolved action
// for THIS event. Last override wins across handlers. A "block" override on
// a non-blockable (text/server) verdict downgrades to "observe"; an
// "escalate" override is honored only when escalation is configured and
// budget remains, otherwise it downgrades to "observe".
type DoomLoopDetectedResult struct {
	OverrideAction DoomLoopAction `json:"overrideAction,omitempty"`
}

// ToolLoopKey is a tool's loop-identity declaration (upstream `loopKey`).
// A nil *ToolLoopKey means "absent": the full arguments are the identity.
//
// Precedence: Exempt, then Func, then Fields.
type ToolLoopKey struct {
	// Func computes key material from the call's arguments. Returning
	// exempt=true exempts THIS call (upstream `null`); returning a nil
	// material with exempt=false falls back to the full arguments with a
	// warning (upstream `undefined`). A panic falls back to full arguments.
	Func func(args any) (material any, exempt bool)
	// Fields is a declarative subset of argument fields.
	Fields []string
	// Exempt statically exempts the tool (upstream `loopKey: false`).
	Exempt bool
}

// ToolWithLoopKey is implemented by tools that declare a loop identity.
type ToolWithLoopKey interface {
	LoopKey() *ToolLoopKey
}

// LoopKeyResolutionKind classifies a LoopKeyResolution.
type LoopKeyResolutionKind string

const (
	LoopKeyResolutionExempt   LoopKeyResolutionKind = "exempt"
	LoopKeyResolutionKey      LoopKeyResolutionKind = "key"
	LoopKeyResolutionFallback LoopKeyResolutionKind = "fallback"
)

// LoopKeyResolution is the result of resolving a ToolLoopKey against one
// call's arguments. KeyMaterial is unset for Exempt; Warning is set only for
// Fallback.
type LoopKeyResolution struct {
	Kind        LoopKeyResolutionKind
	KeyMaterial any
	Warning     string
}

//#endregion

//#region Defaults & Config Resolution

// DefaultDoomLoopLadder: observe at 2, block at 3, stop at 6; steer and
// escalate off.
var DefaultDoomLoopLadder = ResolvedDoomLoopLadder{
	Observe:  2,
	Steer:    0,
	Escalate: 0,
	Block:    3,
	Stop:     6,
}

// DefaultMaxEscalations is the escalation budget when no cap is given.
const DefaultMaxEscalations = 2

// DefaultDoomLoopTextOptions are the text-detector defaults.
var DefaultDoomLoopTextOptions = ResolvedDoomLoopTextOptions{
	Enabled:          true,
	MaxPeriodTokens:  16,
	MinRepeats:       4,
	MinCoveredTokens: 12,
	MaxWindowTokens:  400,
}

// ResolvedEscalationConfig is escalation config with the budget resolved.
type ResolvedEscalationConfig struct {
	Model          string `json:"model,omitempty"`
	Advisor        any    `json:"advisor,omitempty"`
	MaxEscalations int    `json:"maxEscalations"`
}

// ResolvedDoomLoopConfig is the fully-resolved config used by the monitor.
type ResolvedDoomLoopConfig struct {
	Ladder     ResolvedDoomLoopLadder      `json:"ladder"`
	Text       ResolvedDoomLoopTextOptions `json:"text"`
	Escalation *ResolvedEscalationConfig   `json:"escalation"`
}

func doomLoopSanitizeThreshold(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	if *value <= 0 {
		return 0
	}
	return *value
}

var doomLoopLadderOrder = []string{"observe", "steer", "escalate", "block", "stop"}

func (l ResolvedDoomLoopLadder) rung(name string) int {
	switch name {
	case "observe":
		return l.Observe
	case "steer":
		return l.Steer
	case "escalate":
		return l.Escalate
	case "block":
		return l.Block
	case "stop":
		return l.Stop
	}
	return 0
}

func doomLoopLadderHazards(ladder ResolvedDoomLoopLadder) []string {
	var warnings []string
	if ladder.Block > 0 && ladder.Stop <= 0 {
		warnings = append(warnings,
			"[DoomLoop] ladder has block enabled with stop disabled: a model that keeps "+
				"re-issuing a blocked call loops indefinitely (each blocked round still costs a "+
				"model request). Bound the run with stopWhen, or enable the stop rung.")
	}
	for weak := 0; weak < len(doomLoopLadderOrder); weak++ {
		weakName := doomLoopLadderOrder[weak]
		weakThreshold := ladder.rung(weakName)
		if weakThreshold <= 0 {
			continue
		}
		for strong := weak + 1; strong < len(doomLoopLadderOrder); strong++ {
			strongName := doomLoopLadderOrder[strong]
			strongThreshold := ladder.rung(strongName)
			if strongThreshold > 0 && weakThreshold >= strongThreshold {
				warnings = append(warnings, fmt.Sprintf(
					"[DoomLoop] ladder rung %q (%d) can never fire: stronger rung %q (%d) already wins at that streak "+
						"(strongest crossed rung is applied).",
					weakName, weakThreshold, strongName, strongThreshold))
				break
			}
		}
	}
	return warnings
}

func doomLoopAdvisorEnabled(advisor any) bool {
	if advisor == nil {
		return false
	}
	if b, ok := advisor.(bool); ok {
		return b
	}
	if m, ok := advisor.(map[string]any); ok {
		return m != nil
	}
	return true
}

// ResolveDoomLoopOption normalizes the doomLoop option.
//
// Accepted inputs: nil or false → disabled (enabled=false, zero config);
// true → defaults; DoomLoopConfig or *DoomLoopConfig → resolved (a nil
// *DoomLoopConfig is treated as disabled). Any other type is disabled with a
// warning. Warnings (ladder hazards, escalation mismatches) are returned
// rather than logged; callers that want upstream's console.warn behavior
// should log them.
func ResolveDoomLoopOption(option any) (config ResolvedDoomLoopConfig, enabled bool, warnings []string) {
	var cfg DoomLoopConfig
	switch v := option.(type) {
	case nil:
		return ResolvedDoomLoopConfig{}, false, nil
	case bool:
		if !v {
			return ResolvedDoomLoopConfig{}, false, nil
		}
	case DoomLoopConfig:
		cfg = v
	case *DoomLoopConfig:
		if v == nil {
			return ResolvedDoomLoopConfig{}, false, nil
		}
		cfg = *v
	default:
		return ResolvedDoomLoopConfig{}, false, []string{
			fmt.Sprintf("[DoomLoop] ignoring doomLoop option of unsupported type %T; detection disabled", option),
		}
	}

	var ladderInput DoomLoopLadder
	if cfg.Ladder != nil {
		ladderInput = *cfg.Ladder
	}
	ladder := ResolvedDoomLoopLadder{
		Observe:  doomLoopSanitizeThreshold(ladderInput.Observe, DefaultDoomLoopLadder.Observe),
		Steer:    doomLoopSanitizeThreshold(ladderInput.Steer, DefaultDoomLoopLadder.Steer),
		Escalate: doomLoopSanitizeThreshold(ladderInput.Escalate, DefaultDoomLoopLadder.Escalate),
		Block:    doomLoopSanitizeThreshold(ladderInput.Block, DefaultDoomLoopLadder.Block),
		Stop:     doomLoopSanitizeThreshold(ladderInput.Stop, DefaultDoomLoopLadder.Stop),
	}
	warnings = append(warnings, doomLoopLadderHazards(ladder)...)

	var escalation *ResolvedEscalationConfig
	esc := cfg.Escalation
	hasAdvisor := esc != nil && doomLoopAdvisorEnabled(esc.Advisor)
	hasMechanism := esc != nil && (esc.Model != "" || hasAdvisor)
	if hasMechanism {
		escalation = &ResolvedEscalationConfig{
			Model:          esc.Model,
			MaxEscalations: DefaultMaxEscalations,
		}
		if hasAdvisor {
			escalation.Advisor = esc.Advisor
		}
		if esc.MaxEscalations >= 1 {
			escalation.MaxEscalations = esc.MaxEscalations
		}
		if ladder.Escalate <= 0 {
			warnings = append(warnings,
				"[DoomLoop] escalation config provided but the escalate ladder rung is disabled; "+
					"set ladder.escalate to a streak threshold for recovery to trigger.")
		}
	} else if ladder.Escalate > 0 {
		warnings = append(warnings,
			"[DoomLoop] ladder.escalate is enabled but no escalation config (model/advisor) was "+
				"provided; the rung is skipped and verdicts fall through to weaker rungs.")
	}

	text := DefaultDoomLoopTextOptions
	if t := cfg.Text; t != nil {
		if t.Enabled != nil {
			text.Enabled = *t.Enabled
		}
		if t.MaxPeriodTokens > 0 {
			text.MaxPeriodTokens = t.MaxPeriodTokens
		}
		if t.MinRepeats > 0 {
			text.MinRepeats = t.MinRepeats
		}
		if t.MinCoveredTokens > 0 {
			text.MinCoveredTokens = t.MinCoveredTokens
		}
		if t.MaxWindowTokens > 0 {
			text.MaxWindowTokens = t.MaxWindowTokens
		}
	}

	return ResolvedDoomLoopConfig{Ladder: ladder, Text: text, Escalation: escalation}, true, warnings
}

//#endregion

//#region loopKey Resolution

// ResolveLoopKeyMaterial resolves a tool's loop-key declaration against one
// call's validated arguments.
//
//   - nil → the full arguments (Kind key).
//   - Exempt → statically exempt.
//   - Func → called with the arguments: exempt=true exempts this call; a nil
//     material falls back to the full arguments with a warning; a panic falls
//     back to the full arguments with a warning.
//   - Fields → the declared subset; an empty list, or a list whose fields
//     are all absent, falls back to the full arguments with a warning.
func ResolveLoopKeyMaterial(loopKey *ToolLoopKey, args map[string]any) (res LoopKeyResolution) {
	if loopKey == nil {
		return LoopKeyResolution{Kind: LoopKeyResolutionKey, KeyMaterial: args}
	}
	if loopKey.Exempt {
		return LoopKeyResolution{Kind: LoopKeyResolutionExempt}
	}
	if loopKey.Func != nil {
		var (
			material any
			exempt   bool
		)
		panicked := func() (msg string, didPanic bool) {
			defer func() {
				if r := recover(); r != nil {
					msg = fmt.Sprint(r)
					didPanic = true
				}
			}()
			material, exempt = loopKey.Func(args)
			return "", false
		}
		if msg, didPanic := panicked(); didPanic {
			return LoopKeyResolution{
				Kind:        LoopKeyResolutionFallback,
				KeyMaterial: args,
				Warning:     fmt.Sprintf("loopKey threw (%s); falling back to full arguments", msg),
			}
		}
		if exempt {
			return LoopKeyResolution{Kind: LoopKeyResolutionExempt}
		}
		if material == nil {
			return LoopKeyResolution{
				Kind:        LoopKeyResolutionFallback,
				KeyMaterial: args,
				Warning: "loopKey returned undefined; falling back to full arguments. " +
					"Return exempt=true to exempt a call, or a value to use as identity.",
			}
		}
		return LoopKeyResolution{Kind: LoopKeyResolutionKey, KeyMaterial: material}
	}
	if loopKey.Fields != nil {
		if len(loopKey.Fields) == 0 {
			return LoopKeyResolution{
				Kind:        LoopKeyResolutionFallback,
				KeyMaterial: args,
				Warning: "loopKey is an empty field list, which would give every call to this tool the same identity; " +
					"falling back to full arguments. Use Exempt to exempt the tool.",
			}
		}
		subset := map[string]any{}
		for _, field := range loopKey.Fields {
			if v, ok := args[field]; ok {
				subset[field] = v
			}
		}
		if len(subset) == 0 {
			return LoopKeyResolution{
				Kind:        LoopKeyResolutionFallback,
				KeyMaterial: args,
				Warning: fmt.Sprintf("loopKey fields [%s] are all absent from the arguments, which would give every "+
					"call the same identity; falling back to full arguments.", strings.Join(loopKey.Fields, ", ")),
			}
		}
		return LoopKeyResolution{Kind: LoopKeyResolutionKey, KeyMaterial: subset}
	}
	return LoopKeyResolution{
		Kind:        LoopKeyResolutionFallback,
		KeyMaterial: args,
		Warning:     "loopKey has unsupported shape (empty declaration); falling back to full arguments",
	}
}

//#endregion

//#region Canonicalization & Fingerprinting

// MaxCanonicalizeDepth is the maximum nesting depth accepted by
// CanonicalizeKeyMaterial.
const MaxCanonicalizeDepth = 64

var (
	errDoomLoopCircular  = errors.New("cannot canonicalize circular key material for doom-loop fingerprinting")
	errDoomLoopNonFinite = errors.New("cannot canonicalize non-finite number (NaN/Infinity) for doom-loop " +
		"fingerprinting: RFC 8785 has no representation")
	errDoomLoopBigInt = errors.New("cannot canonicalize bigint for doom-loop fingerprinting: RFC 8785 has no " +
		"representation (convert to string or number in loopKey)")
	errDoomLoopDepth = fmt.Errorf("cannot canonicalize key material nested deeper than %d levels for doom-loop "+
		"fingerprinting", MaxCanonicalizeDepth)
)

var (
	doomLoopBigIntType   = reflect.TypeOf(big.Int{})
	doomLoopBigFloatType = reflect.TypeOf(big.Float{})
	doomLoopBigRatType   = reflect.TypeOf(big.Rat{})
	doomLoopJSONNumber   = reflect.TypeOf(json.Number(""))
	doomLoopRawMessage   = reflect.TypeOf(json.RawMessage(nil))
	doomLoopMarshalerT   = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	doomLoopTextMarshalT = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
)

// CanonicalizeKeyMaterial returns the RFC 8785 (JCS) canonical JSON of
// value: object keys sorted by UTF-16 code units (recursively), arrays in
// order, numbers per ECMAScript Number::toString (-0 → 0, 1e21 → 1e+21),
// strings escaped like JSON.stringify (no HTML escaping; lone surrogates —
// carried in Go strings as WTF-8 byte sequences — escape as \udXXX; other
// invalid UTF-8 bytes become U+FFFD).
//
// Go value mapping: nil / nil pointers / nil maps / nil slices → null;
// bool; string; all int/uint/float kinds (converted to float64, like a JS
// number); json.Number; json.RawMessage (parsed); maps with string or
// integer keys; slices/arrays; pointers and interfaces are followed.
// Structs and other json.Marshaler/TextMarshaler values are encoded with
// encoding/json and the result canonicalized. Funcs/chans are dropped from
// objects and serialize as null in arrays (JSON.stringify semantics).
//
// Errors on non-finite numbers, complex numbers, big.Int/Float/Rat
// (upstream bigint), circular references, and nesting deeper than
// MaxCanonicalizeDepth.
func CanonicalizeKeyMaterial(value any) (string, error) {
	c := &doomLoopCanonicalizer{seen: map[doomLoopSeenKey]struct{}{}}
	var sb strings.Builder
	if err := c.canon(&sb, reflect.ValueOf(value), 0); err != nil {
		return "", err
	}
	return sb.String(), nil
}

type doomLoopSeenKey struct {
	kind reflect.Kind
	ptr  uintptr
}

type doomLoopCanonicalizer struct {
	seen map[doomLoopSeenKey]struct{}
}

func doomLoopIsSkippable(v reflect.Value) bool {
	for v.IsValid() && v.Kind() == reflect.Interface {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return false
	}
	switch v.Kind() {
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return true
	}
	return false
}

func (c *doomLoopCanonicalizer) enter(kind reflect.Kind, ptr uintptr) error {
	key := doomLoopSeenKey{kind, ptr}
	if _, ok := c.seen[key]; ok {
		return errDoomLoopCircular
	}
	c.seen[key] = struct{}{}
	return nil
}

func (c *doomLoopCanonicalizer) leave(kind reflect.Kind, ptr uintptr) {
	delete(c.seen, doomLoopSeenKey{kind, ptr})
}

func (c *doomLoopCanonicalizer) canon(sb *strings.Builder, v reflect.Value, depth int) error {
	if depth > MaxCanonicalizeDepth {
		return errDoomLoopDepth
	}
	if !v.IsValid() {
		sb.WriteString("null")
		return nil
	}
	t := v.Type()
	if t.Kind() == reflect.Pointer {
		switch t.Elem() {
		case doomLoopBigIntType, doomLoopBigFloatType, doomLoopBigRatType:
			return errDoomLoopBigInt
		}
	}
	switch t {
	case doomLoopBigIntType, doomLoopBigFloatType, doomLoopBigRatType:
		return errDoomLoopBigInt
	case doomLoopJSONNumber:
		f, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return fmt.Errorf("cannot canonicalize invalid json.Number %q: %w", v.String(), err)
		}
		return doomLoopWriteNumber(sb, f)
	case doomLoopRawMessage:
		return c.canonJSONBytes(sb, v.Bytes(), depth)
	}

	if (t.Implements(doomLoopMarshalerT) || t.Implements(doomLoopTextMarshalT)) &&
		v.Kind() != reflect.Interface && !(v.Kind() == reflect.Pointer && v.IsNil()) {
		return c.canonViaJSON(sb, v, depth)
	}

	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			sb.WriteString("null")
			return nil
		}
		return c.canon(sb, v.Elem(), depth)
	case reflect.Pointer:
		if v.IsNil() {
			sb.WriteString("null")
			return nil
		}
		ptr := v.Pointer()
		if err := c.enter(reflect.Pointer, ptr); err != nil {
			return err
		}
		defer c.leave(reflect.Pointer, ptr)
		return c.canon(sb, v.Elem(), depth)
	case reflect.Bool:
		if v.Bool() {
			sb.WriteString("true")
		} else {
			sb.WriteString("false")
		}
		return nil
	case reflect.String:
		doomLoopWriteString(sb, v.String())
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return doomLoopWriteNumber(sb, float64(v.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return doomLoopWriteNumber(sb, float64(v.Uint()))
	case reflect.Float32:
		// Shortest float32 representation, as a JS number would hold it after
		// a JSON round trip of the float32's decimal form.
		f, _ := strconv.ParseFloat(strconv.FormatFloat(v.Float(), 'g', -1, 32), 64)
		return doomLoopWriteNumber(sb, f)
	case reflect.Float64:
		return doomLoopWriteNumber(sb, v.Float())
	case reflect.Complex64, reflect.Complex128:
		return errors.New("cannot canonicalize complex number for doom-loop fingerprinting: RFC 8785 has no representation")
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		sb.WriteString("null")
		return nil
	case reflect.Slice:
		if v.IsNil() {
			sb.WriteString("null")
			return nil
		}
		if v.Len() > 0 {
			ptr := v.Pointer()
			if err := c.enter(reflect.Slice, ptr); err != nil {
				return err
			}
			defer c.leave(reflect.Slice, ptr)
		}
		return c.canonArray(sb, v, depth)
	case reflect.Array:
		return c.canonArray(sb, v, depth)
	case reflect.Map:
		if v.IsNil() {
			sb.WriteString("null")
			return nil
		}
		ptr := v.Pointer()
		if err := c.enter(reflect.Map, ptr); err != nil {
			return err
		}
		defer c.leave(reflect.Map, ptr)
		return c.canonMap(sb, v, depth)
	case reflect.Struct:
		return c.canonViaJSON(sb, v, depth)
	}
	return fmt.Errorf("cannot canonicalize value of type %s for doom-loop fingerprinting", t)
}

func (c *doomLoopCanonicalizer) canonArray(sb *strings.Builder, v reflect.Value, depth int) error {
	sb.WriteByte('[')
	for i := 0; i < v.Len(); i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		if err := c.canon(sb, v.Index(i), depth+1); err != nil {
			return err
		}
	}
	sb.WriteByte(']')
	return nil
}

type doomLoopMapEntry struct {
	key   string
	units []uint16
	value reflect.Value
}

func (c *doomLoopCanonicalizer) canonMap(sb *strings.Builder, v reflect.Value, depth int) error {
	entries := make([]doomLoopMapEntry, 0, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		k := iter.Key()
		var key string
		switch k.Kind() {
		case reflect.String:
			key = k.String()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			key = strconv.FormatInt(k.Int(), 10)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			key = strconv.FormatUint(k.Uint(), 10)
		default:
			if k.Type().Implements(doomLoopTextMarshalT) {
				b, err := k.Interface().(encoding.TextMarshaler).MarshalText()
				if err != nil {
					return err
				}
				key = string(b)
				break
			}
			return fmt.Errorf("cannot canonicalize map with %s keys for doom-loop fingerprinting", k.Type())
		}
		val := iter.Value()
		if doomLoopIsSkippable(val) {
			continue
		}
		entries = append(entries, doomLoopMapEntry{key: key, units: doomLoopUTF16Units(key), value: val})
	}
	sort.Slice(entries, func(i, j int) bool { return doomLoopCompareUnits(entries[i].units, entries[j].units) < 0 })
	sb.WriteByte('{')
	for i, e := range entries {
		if i > 0 {
			sb.WriteByte(',')
		}
		doomLoopWriteString(sb, e.key)
		sb.WriteByte(':')
		if err := c.canon(sb, e.value, depth+1); err != nil {
			return err
		}
	}
	sb.WriteByte('}')
	return nil
}

func (c *doomLoopCanonicalizer) canonViaJSON(sb *strings.Builder, v reflect.Value, depth int) error {
	b, err := json.Marshal(v.Interface())
	if err != nil {
		return fmt.Errorf("cannot canonicalize %s for doom-loop fingerprinting: %w", v.Type(), err)
	}
	return c.canonJSONBytes(sb, b, depth)
}

func (c *doomLoopCanonicalizer) canonJSONBytes(sb *strings.Builder, b []byte, depth int) error {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return fmt.Errorf("cannot canonicalize invalid JSON for doom-loop fingerprinting: %w", err)
	}
	return c.canon(sb, reflect.ValueOf(decoded), depth)
}

// doomLoopFormatNumber implements ECMAScript Number::toString for finite
// float64 values (which is the RFC 8785 number serialization).
func doomLoopFormatNumber(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", errDoomLoopNonFinite
	}
	if f == 0 {
		return "0", nil
	}
	var sb strings.Builder
	if f < 0 {
		sb.WriteByte('-')
		f = -f
	}
	// Shortest round-trip digits in scientific form: d.ddddde±XX
	s := strconv.FormatFloat(f, 'e', -1, 64)
	mant, expStr, _ := strings.Cut(s, "e")
	digits := strings.Replace(mant, ".", "", 1)
	exp, _ := strconv.Atoi(expStr)
	k := len(digits)
	n := exp + 1
	switch {
	case k <= n && n <= 21:
		sb.WriteString(digits)
		sb.WriteString(strings.Repeat("0", n-k))
	case 0 < n && n <= 21:
		sb.WriteString(digits[:n])
		sb.WriteByte('.')
		sb.WriteString(digits[n:])
	case -6 < n && n <= 0:
		sb.WriteString("0.")
		sb.WriteString(strings.Repeat("0", -n))
		sb.WriteString(digits)
	default:
		sb.WriteByte(digits[0])
		if k > 1 {
			sb.WriteByte('.')
			sb.WriteString(digits[1:])
		}
		sb.WriteByte('e')
		if n-1 >= 0 {
			sb.WriteByte('+')
		} else {
			sb.WriteByte('-')
		}
		e := n - 1
		if e < 0 {
			e = -e
		}
		sb.WriteString(strconv.Itoa(e))
	}
	return sb.String(), nil
}

func doomLoopWriteNumber(sb *strings.Builder, f float64) error {
	s, err := doomLoopFormatNumber(f)
	if err != nil {
		return err
	}
	sb.WriteString(s)
	return nil
}

// doomLoopDecodeWTF8 decodes one code point at s[i:], recognizing WTF-8
// encoded surrogates (ED A0..BF xx) that utf8.DecodeRuneInString rejects.
// It returns the code point (a surrogate in 0xD800..0xDFFF for WTF-8
// surrogates, utf8.RuneError for invalid bytes) and its byte width.
func doomLoopDecodeWTF8(s string, i int) (rune, int) {
	r, size := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && size == 1 && i+2 < len(s) && s[i] == 0xED &&
		s[i+1] >= 0xA0 && s[i+1] <= 0xBF && s[i+2] >= 0x80 && s[i+2] <= 0xBF {
		return rune(0xD000) | rune(s[i+1]&0x3F)<<6 | rune(s[i+2]&0x3F), 3
	}
	return r, size
}

// doomLoopUTF16Units converts s (UTF-8 / WTF-8) into UTF-16 code units, as
// the string would exist in JavaScript.
func doomLoopUTF16Units(s string) []uint16 {
	units := make([]uint16, 0, len(s))
	for i := 0; i < len(s); {
		r, size := doomLoopDecodeWTF8(s, i)
		i += size
		if r >= 0xD800 && r <= 0xDFFF {
			units = append(units, uint16(r))
			continue
		}
		if r >= 0x10000 {
			hi, lo := utf16.EncodeRune(r)
			units = append(units, uint16(hi), uint16(lo))
			continue
		}
		units = append(units, uint16(r))
	}
	return units
}

func doomLoopCompareUnits(a, b []uint16) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

const doomLoopHex = "0123456789abcdef"

// doomLoopWriteString writes s as a JSON string exactly like ECMAScript
// JSON.stringify (well-formed variant): short escapes for \b \t \n \f \r " \,
// \u00XX for other control characters, \uDXXX for lone surrogates, all else
// literal.
func doomLoopWriteString(sb *strings.Builder, s string) {
	units := doomLoopUTF16Units(s)
	sb.WriteByte('"')
	for i := 0; i < len(units); i++ {
		u := units[i]
		switch {
		case u == '"':
			sb.WriteString(`\"`)
		case u == '\\':
			sb.WriteString(`\\`)
		case u == '\b':
			sb.WriteString(`\b`)
		case u == '\f':
			sb.WriteString(`\f`)
		case u == '\n':
			sb.WriteString(`\n`)
		case u == '\r':
			sb.WriteString(`\r`)
		case u == '\t':
			sb.WriteString(`\t`)
		case u < 0x20:
			sb.WriteString(`\u00`)
			sb.WriteByte(doomLoopHex[u>>4])
			sb.WriteByte(doomLoopHex[u&0xF])
		case u >= 0xD800 && u <= 0xDBFF && i+1 < len(units) && units[i+1] >= 0xDC00 && units[i+1] <= 0xDFFF:
			sb.WriteRune(utf16.DecodeRune(rune(u), rune(units[i+1])))
			i++
		case u >= 0xD800 && u <= 0xDFFF:
			sb.WriteString(`\u`)
			sb.WriteByte(doomLoopHex[u>>12])
			sb.WriteByte(doomLoopHex[(u>>8)&0xF])
			sb.WriteByte(doomLoopHex[(u>>4)&0xF])
			sb.WriteByte(doomLoopHex[u&0xF])
		default:
			sb.WriteRune(rune(u))
		}
	}
	sb.WriteByte('"')
}

func doomLoopSHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// FingerprintKeyMaterial returns sha256(utf8(jcs(keyMaterial))) as 64-char
// lowercase hex.
func FingerprintKeyMaterial(keyMaterial any) (string, error) {
	canonical, err := CanonicalizeKeyMaterial(keyMaterial)
	if err != nil {
		return "", err
	}
	return doomLoopSHA256Hex(canonical), nil
}

// FingerprintToolCall returns sha256(utf8(toolName + "\n" +
// jcs(keyMaterial))) as 64-char lowercase hex.
func FingerprintToolCall(toolName string, keyMaterial any) (string, error) {
	canonical, err := CanonicalizeKeyMaterial(keyMaterial)
	if err != nil {
		return "", err
	}
	return doomLoopSHA256Hex(toolName + "\n" + canonical), nil
}

//#endregion

//#region Text Repetition Detection

// TextRepetitionResult describes a repeating token block at the tail of a
// response.
type TextRepetitionResult struct {
	// Repeats is the number of consecutive repeats (feeds the ladder).
	Repeats int `json:"repeats"`
	// PeriodTokens is the block length in whitespace-delimited tokens.
	PeriodTokens int `json:"periodTokens"`
	// CoveredTokens = Repeats × PeriodTokens.
	CoveredTokens int `json:"coveredTokens"`
	// Sample is the repeating block itself.
	Sample string `json:"sample"`
}

// doomLoopIsJSSpace reports whether r matches ECMAScript's \s.
func doomLoopIsJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

func doomLoopFields(s string) []string {
	var out []string
	start := -1
	for i := 0; i < len(s); {
		r, size := doomLoopDecodeWTF8(s, i)
		if doomLoopIsJSSpace(r) {
			if start >= 0 {
				out = append(out, s[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
		i += size
	}
	if start >= 0 {
		out = append(out, s[start:])
	}
	return out
}

// doomLoopTailUTF16 returns the last budget UTF-16 code units of s (as JS
// text.slice(-budget) would). A cut through a surrogate pair keeps the low
// surrogate as a WTF-8 sequence, as JS would keep a lone surrogate.
func doomLoopTailUTF16(s string, budget int) string {
	// Fast path: byte length bounds UTF-16 length from above.
	if len(s) <= budget {
		return s
	}
	total := 0
	for i := 0; i < len(s); {
		r, size := doomLoopDecodeWTF8(s, i)
		total += doomLoopUTF16Width(r)
		i += size
	}
	if total <= budget {
		return s
	}
	skip := total - budget
	count := 0
	for i := 0; i < len(s); {
		if count == skip {
			return s[i:]
		}
		r, size := doomLoopDecodeWTF8(s, i)
		width := doomLoopUTF16Width(r)
		if count+width > skip {
			// The cut splits a surrogate pair: keep the lone low surrogate.
			_, lo := utf16.EncodeRune(r)
			return string([]byte{0xED, byte(0xA0 | (lo>>6)&0x3F), byte(0x80 | lo&0x3F)}) + s[i+size:]
		}
		count += width
		i += size
	}
	return ""
}

func doomLoopUTF16Width(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

// DetectTextRepetition detects a period-p token block repeating at the tail
// of text. Zero option fields use defaults. Only the trailing
// MaxWindowTokens×64 UTF-16 code units are examined. Ties on covered tokens
// prefer the smallest period. Returns nil when nothing meets the
// thresholds. KNOWN LIMIT: blocks must repeat exactly.
func DetectTextRepetition(text string, options DoomLoopTextOptions) *TextRepetitionResult {
	maxPeriodTokens := options.MaxPeriodTokens
	if maxPeriodTokens <= 0 {
		maxPeriodTokens = DefaultDoomLoopTextOptions.MaxPeriodTokens
	}
	minRepeats := options.MinRepeats
	if minRepeats <= 0 {
		minRepeats = DefaultDoomLoopTextOptions.MinRepeats
	}
	minCoveredTokens := options.MinCoveredTokens
	if minCoveredTokens <= 0 {
		minCoveredTokens = DefaultDoomLoopTextOptions.MinCoveredTokens
	}
	maxWindowTokens := options.MaxWindowTokens
	if maxWindowTokens <= 0 {
		maxWindowTokens = DefaultDoomLoopTextOptions.MaxWindowTokens
	}

	tail := doomLoopTailUTF16(text, maxWindowTokens*64)
	tokens := doomLoopFields(tail)
	if len(tokens) > maxWindowTokens {
		tokens = tokens[len(tokens)-maxWindowTokens:]
	}
	minTokens := minCoveredTokens
	if minTokens < 2 {
		minTokens = 2
	}
	if len(tokens) < minTokens {
		return nil
	}

	var best *TextRepetitionResult
	maxPeriod := maxPeriodTokens
	if half := len(tokens) / 2; half < maxPeriod {
		maxPeriod = half
	}
	n := len(tokens)
	for period := 1; period <= maxPeriod; period++ {
		repeats := 1
	outer:
		for start := n - 2*period; start >= 0; start -= period {
			for i := 0; i < period; i++ {
				if tokens[start+i] != tokens[n-period+i] {
					break outer
				}
			}
			repeats++
		}
		covered := repeats * period
		if repeats >= minRepeats && covered >= minCoveredTokens {
			if best == nil || covered > best.CoveredTokens {
				best = &TextRepetitionResult{
					Repeats:       repeats,
					PeriodTokens:  period,
					CoveredTokens: covered,
					Sample:        strings.Join(tokens[n-period:], " "),
				}
			}
		}
	}
	return best
}

//#endregion

//#region Ladder Resolution

// ResolveLadderAction maps a streak onto the strongest crossed ladder rung,
// or "" when none is crossed. allowBlock=false (text / server-tool verdicts)
// lets a block-level streak fall through to escalate/steer/observe while
// stop still stops. allowEscalate=false (no mechanism or budget exhausted)
// skips the escalate rung. Upstream's allowEscalate defaults to true.
func ResolveLadderAction(ladder ResolvedDoomLoopLadder, streak int, allowBlock, allowEscalate bool) DoomLoopAction {
	meets := func(threshold int) bool { return threshold > 0 && streak >= threshold }
	switch {
	case meets(ladder.Stop):
		return DoomLoopActionStop
	case allowBlock && meets(ladder.Block):
		return DoomLoopActionBlock
	case allowEscalate && meets(ladder.Escalate):
		return DoomLoopActionEscalate
	case meets(ladder.Steer):
		return DoomLoopActionSteer
	case meets(ladder.Observe):
		return DoomLoopActionObserve
	}
	return ""
}

//#endregion

//#region Monitor

// doomLoopStreakEntry is the in-memory streak entry: serialized shape plus
// run-local round bookkeeping (see upstream StreakEntry).
type doomLoopStreakEntry struct {
	fingerprint string
	streak      int
	// roundFingerprints: the round's complete (declared) set, sorted. nil =
	// absent.
	roundFingerprints []string
	// callStreaks: the CURRENT round's per-call counts. nil = absent.
	callStreaks map[string]int

	hasRound      bool
	round         int
	seenThisRound map[string]struct{}

	priorRoundFingerprints []string
	priorStreak            int
	priorCallStreaks       map[string]int
}

func doomLoopCallStreaksReconstructible(e *doomLoopStreakEntry) bool {
	counts := e.callStreaks
	if counts == nil {
		return true
	}
	set := e.roundFingerprints
	if set == nil {
		set = []string{e.fingerprint}
	}
	if len(counts) != len(set) {
		return false
	}
	for key, count := range counts {
		if !doomLoopContains(set, key) || count != e.streak {
			return false
		}
	}
	return true
}

func doomLoopContains(set []string, value string) bool {
	for _, v := range set {
		if v == value {
			return true
		}
	}
	return false
}

func doomLoopSetsMatch(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// DoomLoopRoundCall is one call's (toolName, keyMaterial) for DeclareRound.
type DoomLoopRoundCall struct {
	ToolName    string
	KeyMaterial any
}

// DoomLoopRecordOptions tunes RecordToolCallWithOptions.
type DoomLoopRecordOptions struct {
	// DisallowBlock is true for post-execution records (server tools):
	// block is meaningless. Upstream allowBlock defaults to true.
	DisallowBlock bool
	// Detector is the verdict label; default tool-fingerprint.
	Detector DoomLoopDetectorKind
}

// DoomLoopMonitor is a pure state machine over the recorded transcript: feed
// it tool calls and assistant texts, get verdicts back. Safe for concurrent
// use (all methods are mutex-protected).
type DoomLoopMonitor struct {
	mu              sync.Mutex
	config          ResolvedDoomLoopConfig
	tools           map[string]*doomLoopStreakEntry
	text            *doomLoopStreakEntry
	escalationsUsed int
	declaredRound   *doomLoopDeclaredRound
	// warn receives diagnostics (default log.Printf).
	warn func(string)
}

type doomLoopDeclaredRound struct {
	round        int
	fingerprints map[string][]string
}

// NewDoomLoopMonitor creates a monitor for a resolved config.
func NewDoomLoopMonitor(config ResolvedDoomLoopConfig) *DoomLoopMonitor {
	return &DoomLoopMonitor{
		config: config,
		tools:  map[string]*doomLoopStreakEntry{},
		warn:   func(msg string) { log.Print(msg) },
	}
}

// NewDoomLoopMonitorWithState creates a monitor and restores persisted
// state (see Restore). A nil state is ignored.
func NewDoomLoopMonitorWithState(config ResolvedDoomLoopConfig, initialState any) *DoomLoopMonitor {
	m := NewDoomLoopMonitor(config)
	if initialState != nil {
		m.Restore(initialState)
	}
	return m
}

// SetWarningHandler replaces the diagnostics sink (default log.Print). A
// nil handler silences warnings.
func (m *DoomLoopMonitor) SetWarningHandler(handler func(string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if handler == nil {
		handler = func(string) {}
	}
	m.warn = handler
}

// Config returns the monitor's resolved configuration.
func (m *DoomLoopMonitor) Config() ResolvedDoomLoopConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.config
}

// DeclareRound declares the complete set of calls a round will make, before
// any of them is recorded. Idempotent per round and safe to skip (per-call
// detection needs no declaration). Unhashable key material is excluded from
// the declared set with a warning. Never serialized.
func (m *DoomLoopMonitor) DeclareRound(round int, calls []DoomLoopRoundCall) {
	m.mu.Lock()
	defer m.mu.Unlock()
	collected := map[string]map[string]struct{}{}
	for _, call := range calls {
		fp, err := FingerprintToolCall(call.ToolName, call.KeyMaterial)
		if err != nil {
			m.warn(fmt.Sprintf("[DoomLoop] could not fingerprint a %q call while declaring round %d; "+
				"excluding it from the round set: %v", call.ToolName, round, err))
			continue
		}
		set := collected[call.ToolName]
		if set == nil {
			set = map[string]struct{}{}
			collected[call.ToolName] = set
		}
		set[fp] = struct{}{}
	}
	fingerprints := make(map[string][]string, len(collected))
	for name, set := range collected {
		list := make([]string, 0, len(set))
		for fp := range set {
			list = append(list, fp)
		}
		sort.Strings(list)
		fingerprints[name] = list
	}
	m.declaredRound = &doomLoopDeclaredRound{round: round, fingerprints: fingerprints}
}

func (m *DoomLoopMonitor) canEscalateLocked() bool {
	return m.config.Escalation != nil && m.escalationsUsed < m.config.Escalation.MaxEscalations
}

// CanEscalate reports whether the escalate rung can still fire: a mechanism
// is configured and the budget is not exhausted.
func (m *DoomLoopMonitor) CanEscalate() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.canEscalateLocked()
}

// ConsumeEscalation consumes one escalation from the budget. The engine
// calls this when it actually applies the recovery, not at verdict time.
func (m *DoomLoopMonitor) ConsumeEscalation() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.escalationsUsed++
}

// EscalationsUsed returns the number of escalations consumed so far.
func (m *DoomLoopMonitor) EscalationsUsed() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.escalationsUsed
}

// GetState snapshots the serializable detector state (deep copy). Round
// markers are dropped. StopVerdict/PendingSteer are engine-owned and left
// unset.
func (m *DoomLoopMonitor) GetState() DoomLoopSerializedState {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := DoomLoopSerializedState{Tools: make(map[string]DoomLoopStreak, len(m.tools))}
	for name, entry := range m.tools {
		s := DoomLoopStreak{Fingerprint: entry.fingerprint, Streak: entry.streak}
		if len(entry.roundFingerprints) > 1 {
			s.RoundFingerprints = append([]string(nil), entry.roundFingerprints...)
		}
		if entry.callStreaks != nil && !doomLoopCallStreaksReconstructible(entry) {
			s.CallStreaks = make(map[string]int, len(entry.callStreaks))
			for k, v := range entry.callStreaks {
				s.CallStreaks[k] = v
			}
		}
		state.Tools[name] = s
	}
	if m.text != nil {
		state.Text = &DoomLoopStreak{Fingerprint: m.text.fingerprint, Streak: m.text.streak}
	}
	if m.escalationsUsed > 0 {
		state.EscalationsUsed = m.escalationsUsed
	}
	return state
}

// doomLoopLenientStreak is the caller-writable persisted shape, decoded
// leniently so one malformed field cannot poison the rest.
type doomLoopLenientStreak struct {
	Fingerprint       json.RawMessage            `json:"fingerprint"`
	Streak            json.RawMessage            `json:"streak"`
	RoundFingerprints json.RawMessage            `json:"roundFingerprints"`
	CallStreaks       map[string]json.RawMessage `json:"callStreaks"`
}

func doomLoopParseStreak(raw json.RawMessage) (fingerprint string, streak float64, ok bool, lenient doomLoopLenientStreak) {
	if err := json.Unmarshal(raw, &lenient); err != nil {
		// Could be a non-object; also retry without callStreaks if that field
		// alone is malformed.
		var minimal struct {
			Fingerprint       json.RawMessage `json:"fingerprint"`
			Streak            json.RawMessage `json:"streak"`
			RoundFingerprints json.RawMessage `json:"roundFingerprints"`
		}
		if err2 := json.Unmarshal(raw, &minimal); err2 != nil {
			return "", 0, false, lenient
		}
		lenient = doomLoopLenientStreak{
			Fingerprint:       minimal.Fingerprint,
			Streak:            minimal.Streak,
			RoundFingerprints: minimal.RoundFingerprints,
		}
	}
	if json.Unmarshal(lenient.Fingerprint, &fingerprint) != nil || len(lenient.Fingerprint) == 0 ||
		lenient.Fingerprint[0] != '"' {
		return "", 0, false, lenient
	}
	if len(lenient.Streak) == 0 || string(lenient.Streak) == "null" || json.Unmarshal(lenient.Streak, &streak) != nil {
		return "", 0, false, lenient
	}
	if math.IsNaN(streak) || math.IsInf(streak, 0) {
		return "", 0, false, lenient
	}
	return fingerprint, streak, true, lenient
}

func doomLoopRestoreStreakEntry(fingerprint string, rawStreak float64, lenient doomLoopLenientStreak) *doomLoopStreakEntry {
	persistedSet := []string{fingerprint}
	if len(lenient.RoundFingerprints) > 0 {
		var set []string
		if json.Unmarshal(lenient.RoundFingerprints, &set) == nil && len(set) > 1 {
			persistedSet = append([]string(nil), set...)
			sort.Strings(persistedSet)
		}
	}
	persistedCallStreaks := map[string]int{}
	for fp, raw := range lenient.CallStreaks {
		var count float64
		if json.Unmarshal(raw, &count) == nil && !math.IsNaN(count) && !math.IsInf(count, 0) && count >= 1 {
			persistedCallStreaks[fp] = int(math.Floor(count))
		}
	}
	streak := math.Min(math.Max(math.Floor(rawStreak), 1), 1_000_000)
	entry := &doomLoopStreakEntry{
		fingerprint:       fingerprint,
		streak:            int(streak),
		roundFingerprints: persistedSet,
	}
	if len(persistedCallStreaks) > 0 {
		entry.callStreaks = persistedCallStreaks
	} else {
		entry.callStreaks = make(map[string]int, len(persistedSet))
		for _, member := range persistedSet {
			entry.callStreaks[member] = entry.streak
		}
	}
	return entry
}

// Restore restores persisted state. Accepts DoomLoopSerializedState,
// *DoomLoopSerializedState, raw JSON ([]byte, json.RawMessage, string), or
// any JSON-marshalable value (e.g. a decoded map[string]any). Invalid blobs
// are ignored with a warning; individual malformed entries are skipped.
// Engine-owned fields (StopVerdict, PendingSteer) are ignored here.
func (m *DoomLoopMonitor) Restore(state any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var raw []byte
	switch v := state.(type) {
	case nil:
		m.warn("[DoomLoop] Ignoring invalid persisted doom-loop state")
		return
	case *DoomLoopSerializedState:
		if v == nil {
			m.warn("[DoomLoop] Ignoring invalid persisted doom-loop state")
			return
		}
		raw, _ = json.Marshal(v)
	case []byte:
		raw = v
	case json.RawMessage:
		raw = v
	case string:
		raw = []byte(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			m.warn("[DoomLoop] Ignoring invalid persisted doom-loop state")
			return
		}
		raw = b
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		m.warn("[DoomLoop] Ignoring invalid persisted doom-loop state")
		return
	}
	tools := map[string]*doomLoopStreakEntry{}
	if rawTools, ok := top["tools"]; ok {
		var entries map[string]json.RawMessage
		if json.Unmarshal(rawTools, &entries) == nil {
			for name, rawEntry := range entries {
				if fp, streak, ok, lenient := doomLoopParseStreak(rawEntry); ok {
					tools[name] = doomLoopRestoreStreakEntry(fp, streak, lenient)
				}
			}
		}
	}
	m.tools = tools
	m.text = nil
	if rawText, ok := top["text"]; ok {
		if fp, streak, ok, _ := doomLoopParseStreak(rawText); ok {
			m.text = &doomLoopStreakEntry{fingerprint: fp, streak: int(math.Floor(streak))}
		}
	}
	m.escalationsUsed = 0
	if rawUsed, ok := top["escalationsUsed"]; ok {
		var used float64
		if json.Unmarshal(rawUsed, &used) == nil && !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0 {
			m.escalationsUsed = int(math.Floor(used))
		}
	}
}

// RecordToolCall records one client tool call (detector tool-fingerprint,
// blockable). See RecordToolCallWithOptions.
func (m *DoomLoopMonitor) RecordToolCall(toolName string, keyMaterial any, round int) (DoomLoopCallRecord, error) {
	return m.RecordToolCallWithOptions(toolName, keyMaterial, round, DoomLoopRecordOptions{})
}

// RecordServerToolCall records a post-execution server-tool call: block is
// disallowed and the verdict detector is server-tool-fingerprint.
func (m *DoomLoopMonitor) RecordServerToolCall(toolName string, keyMaterial any, round int) (DoomLoopCallRecord, error) {
	return m.RecordToolCallWithOptions(toolName, keyMaterial, round, DoomLoopRecordOptions{
		DisallowBlock: true,
		Detector:      DoomLoopDetectorServerToolFingerprint,
	})
}

// RecordToolCallWithOptions records one tool call and returns the streak
// record plus any verdict.
//
//   - Per tool: interleaved calls to other tools do not reset a tool's streak.
//   - Per round: the same (tool, fingerprint) recorded again in the SAME round
//     is a duplicate (DuplicateInRound, streak not incremented).
//   - A round's identity is the set of fingerprints the tool was called with
//     (declared via DeclareRound); a differing set (including a superset)
//     resets the round streak to 1. Every member reports the round's streak.
//   - Per-call streaks count consecutive rounds an exact call was issued in,
//     regardless of its round-mates; the stronger of the two decides.
//
// Returns the canonicalization error for unhashable key material; callers
// must fall back (e.g. to the full arguments) and must not fail the call.
func (m *DoomLoopMonitor) RecordToolCallWithOptions(toolName string, keyMaterial any, round int,
	options DoomLoopRecordOptions) (DoomLoopCallRecord, error) {
	fingerprint, err := FingerprintToolCall(toolName, keyMaterial)
	if err != nil {
		return DoomLoopCallRecord{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	previous := m.tools[toolName]
	isSameRound := previous != nil && previous.hasRound && previous.round == round

	var declared []string
	if m.declaredRound != nil && m.declaredRound.round == round {
		declared = m.declaredRound.fingerprints[toolName]
	}
	declaredMember := declared != nil && doomLoopContains(declared, fingerprint)

	var seen map[string]struct{}
	if isSameRound {
		seen = previous.seenThisRound
	}
	_, duplicateInRound := seen[fingerprint]

	var priorSet []string
	priorStreak := 0
	var priorCallStreaks map[string]int
	switch {
	case isSameRound:
		priorSet = previous.priorRoundFingerprints
		priorStreak = previous.priorStreak
		priorCallStreaks = previous.priorCallStreaks
	case previous != nil:
		priorSet = previous.roundFingerprints
		if priorSet == nil {
			priorSet = []string{previous.fingerprint}
		}
		priorStreak = previous.streak
		priorCallStreaks = previous.callStreaks
	}
	if priorCallStreaks == nil {
		priorCallStreaks = map[string]int{}
	}
	score := func(set []string) int {
		if priorSet != nil && doomLoopSetsMatch(priorSet, set) {
			return priorStreak + 1
		}
		return 1
	}
	callStreak := priorCallStreaks[fingerprint] + 1

	callSet := []string{fingerprint}
	if declaredMember {
		callSet = declared
	}
	streak := score(callSet)
	roundSet := declared
	if roundSet == nil {
		roundSet = []string{fingerprint}
	}

	storedFingerprint := fingerprint
	if declared != nil && !declaredMember && previous != nil {
		storedFingerprint = previous.fingerprint
	}
	if seen == nil {
		seen = map[string]struct{}{}
	}
	seen[fingerprint] = struct{}{}

	var callStreaks map[string]int
	if isSameRound && previous.callStreaks != nil {
		callStreaks = previous.callStreaks
		callStreaks[fingerprint] = callStreak
	} else {
		callStreaks = map[string]int{fingerprint: callStreak}
	}

	m.tools[toolName] = &doomLoopStreakEntry{
		fingerprint:            storedFingerprint,
		hasRound:               true,
		round:                  round,
		seenThisRound:          seen,
		roundFingerprints:      roundSet,
		streak:                 score(roundSet),
		priorRoundFingerprints: priorSet,
		priorStreak:            priorStreak,
		priorCallStreaks:       priorCallStreaks,
		callStreaks:            callStreaks,
	}

	effectiveStreak := streak
	if callStreak > effectiveStreak {
		effectiveStreak = callStreak
	}
	action := ResolveLadderAction(m.config.Ladder, effectiveStreak, !options.DisallowBlock, m.canEscalateLocked())
	record := DoomLoopCallRecord{
		Fingerprint:      fingerprint,
		Streak:           effectiveStreak,
		DuplicateInRound: duplicateInRound,
	}
	if action == "" {
		return record, nil
	}
	detector := options.Detector
	if detector == "" {
		detector = DoomLoopDetectorToolFingerprint
	}
	record.Verdict = &DoomLoopVerdict{
		Detector:    detector,
		Action:      action,
		Streak:      effectiveStreak,
		Fingerprint: fingerprint,
		ToolName:    toolName,
		Message:     doomLoopToolVerdictMessage(toolName, fingerprint, callSet, streak, callStreak, declaredMember),
	}
	return record, nil
}

// ResetTextStreak clears the cross-step text streak (called when a late
// async-tool result is injected). Tool streaks are kept.
func (m *DoomLoopMonitor) ResetTextStreak() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.text = nil
}

func doomLoopNormalizeWhitespace(text string) string {
	return strings.Join(doomLoopFields(text), " ")
}

// RecordAssistantText records one step's assistant text and returns the
// strongest verdict from the two text detectors (text-repetition within the
// response, text-streak across steps), or nil. Empty/whitespace-only text is
// a no-op: it neither counts nor resets the cross-step streak.
func (m *DoomLoopMonitor) RecordAssistantText(text string) *DoomLoopVerdict {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.config.Text.Enabled {
		return nil
	}
	normalized := doomLoopNormalizeWhitespace(text)
	if normalized == "" {
		return nil
	}

	var withinResponse *DoomLoopVerdict
	t := m.config.Text
	repetition := DetectTextRepetition(normalized, DoomLoopTextOptions{
		MaxPeriodTokens:  t.MaxPeriodTokens,
		MinRepeats:       t.MinRepeats,
		MinCoveredTokens: t.MinCoveredTokens,
		MaxWindowTokens:  t.MaxWindowTokens,
	})
	if repetition != nil {
		action := ResolveLadderAction(m.config.Ladder, repetition.Repeats, false, m.canEscalateLocked())
		if action != "" {
			fp, _ := FingerprintKeyMaterial(repetition.Sample)
			withinResponse = &DoomLoopVerdict{
				Detector:    DoomLoopDetectorTextRepetition,
				Action:      action,
				Streak:      repetition.Repeats,
				Fingerprint: fp,
				Message: fmt.Sprintf("Doom loop suspected: the response repeats \"%s\" %d times in a row. "+
					"Stop repeating and take a different approach.", repetition.Sample, repetition.Repeats),
			}
		}
	}

	fingerprint, _ := FingerprintKeyMaterial(normalized)
	streak := 1
	if m.text != nil && m.text.fingerprint == fingerprint {
		streak = m.text.streak + 1
	}
	m.text = &doomLoopStreakEntry{fingerprint: fingerprint, streak: streak}
	var crossStep *DoomLoopVerdict
	if action := ResolveLadderAction(m.config.Ladder, streak, false, m.canEscalateLocked()); action != "" {
		crossStep = &DoomLoopVerdict{
			Detector:    DoomLoopDetectorTextStreak,
			Action:      action,
			Streak:      streak,
			Fingerprint: fingerprint,
			Message: fmt.Sprintf("Doom loop suspected: the assistant produced identical text for %d "+
				"consecutive turns. Stop repeating and take a different approach.", streak),
		}
	}
	return doomLoopStrongerVerdict(withinResponse, crossStep)
}

func doomLoopStrongerVerdict(a, b *DoomLoopVerdict) *DoomLoopVerdict {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	// Within-response wins ties: its message names the repeated block.
	if b.Action.Strength() > a.Action.Strength() {
		return b
	}
	return a
}

//#endregion

// doomLoopSummarizeRound is a short, stable identity for a round's set.
func doomLoopSummarizeRound(fingerprints []string) string {
	n := len(fingerprints)
	if n > 3 {
		n = 3
	}
	shown := make([]string, n)
	for i := 0; i < n; i++ {
		fp := fingerprints[i]
		if len(fp) > 8 {
			fp = fp[:8]
		}
		shown[i] = fp
	}
	if len(fingerprints) > 3 {
		return fmt.Sprintf("%s+%d more…", strings.Join(shown, "+"), len(fingerprints)-3)
	}
	return strings.Join(shown, "+") + "…"
}

func doomLoopToolVerdictMessage(toolName, fingerprint string, callSet []string, roundStreak, callStreak int,
	roundDeclared bool) string {
	if callStreak > roundStreak || !roundDeclared {
		return fmt.Sprintf("Doom loop suspected: this exact \"%s\" call has been repeated across "+
			"consecutive rounds. Repeating it will not change the result. "+
			"Take a different approach, or explain why repetition is required.", toolName)
	}
	if len(callSet) > 1 {
		return fmt.Sprintf("Doom loop suspected: tool \"%s\" was invoked in %d consecutive rounds "+
			"with the same set of %d parallel calls (round identity %s). Reissuing the same fan-out "+
			"will not change the results. Take a different approach, or explain why repetition is required.",
			toolName, roundStreak, len(callSet), doomLoopSummarizeRound(callSet))
	}
	short := fingerprint
	if len(short) > 16 {
		short = short[:16]
	}
	return fmt.Sprintf("Doom loop suspected: tool \"%s\" was invoked in %d consecutive rounds "+
		"with identical arguments (fingerprint %s…). Repeating the call "+
		"will not change the result. Take a different approach, or explain why repetition is required.",
		toolName, roundStreak, short)
}
