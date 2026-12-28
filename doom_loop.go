package agent

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// Doom-loop detection for the tool-execution loop (upstream lib/doom-loop.ts).
//
// A "doom loop" is a run that stops making progress while continuing to spend:
// the model re-issues the same tool call with identical arguments, or emits the
// same text over and over. This file holds the deterministic detection
// primitives; the engine wires them into the loop.
//
//   - Deterministic: every verdict is a pure function of the recorded sequence
//     of tool calls and assistant texts.
//   - Cross-port fingerprints: key material is canonicalized per RFC 8785 (JCS)
//     and hashed with SHA-256. testdata/doom-loop-fingerprints.json is the
//     conformance contract shared with the other SDKs.
//   - Round-scoped streaks: a streak measures the model re-issuing a call after
//     seeing its result. N identical calls in one round count once, and a
//     round's identity for one tool is the set of fingerprints it was called
//     with, which must be declared before any of its calls is scored.
//   - Never the cause of failure: any internal error degrades to a fallback
//     identity or skips detection for that call.

// DoomLoopAction is an escalation action, weakest to strongest: observe, steer,
// escalate, block, stop.
type DoomLoopAction string

const (
	// DoomLoopActionObserve emits the DoomLoopDetected hook only.
	DoomLoopActionObserve DoomLoopAction = "observe"
	// DoomLoopActionSteer injects a corrective user message before the next
	// model turn; the call still runs.
	DoomLoopActionSteer DoomLoopAction = "steer"
	// DoomLoopActionEscalate runs the next turn with more intelligence (a
	// stronger model and/or a forced advisor consult); the call still runs.
	DoomLoopActionEscalate DoomLoopAction = "escalate"
	// DoomLoopActionBlock refuses the tool call with a synthesized error output.
	DoomLoopActionBlock DoomLoopAction = "block"
	// DoomLoopActionStop halts the run before the next model request.
	DoomLoopActionStop DoomLoopAction = "stop"
)

// strength orders actions weakest to strongest.
func (a DoomLoopAction) strength() int {
	switch a {
	case DoomLoopActionSteer:
		return 1
	case DoomLoopActionEscalate:
		return 2
	case DoomLoopActionBlock:
		return 3
	case DoomLoopActionStop:
		return 4
	default:
		return 0
	}
}

// DoomLoopDetectorKind identifies which detector produced a verdict.
type DoomLoopDetectorKind string

const (
	DoomLoopDetectorToolFingerprint       DoomLoopDetectorKind = "tool-fingerprint"
	DoomLoopDetectorServerToolFingerprint DoomLoopDetectorKind = "server-tool-fingerprint"
	DoomLoopDetectorTextRepetition        DoomLoopDetectorKind = "text-repetition"
	DoomLoopDetectorTextStreak            DoomLoopDetectorKind = "text-streak"
)

// DoomLoopVerdict is a doom-loop detection event.
//
// Streak is the repetition count that crossed a ladder threshold: consecutive
// rounds for the fingerprint detectors, consecutive repeats of a token block
// for text-repetition, and consecutive identical steps for text-streak.
type DoomLoopVerdict struct {
	Detector DoomLoopDetectorKind `json:"detector"`
	Action   DoomLoopAction       `json:"action"`
	Streak   int                  `json:"streak"`
	// Fingerprint identifies the repeated unit (call identity or text).
	Fingerprint string `json:"fingerprint"`
	// ToolName is present for fingerprint verdicts only.
	ToolName string `json:"toolName,omitempty"`
	// Message is used verbatim for block outputs and steer messages.
	Message string `json:"message"`
}

// DoomLoopCallRecord is the result of recording one tool call.
//
// DuplicateInRound is true when the same (tool, fingerprint) was already
// recorded in this round: the streak did not increment and the caller should
// reuse the decision it applied for the first occurrence.
type DoomLoopCallRecord struct {
	Fingerprint      string
	Streak           int
	DuplicateInRound bool
	// Verdict is nil when no ladder rung was crossed.
	Verdict *DoomLoopVerdict
}

// DoomLoopThreshold is the streak at which a ladder rung fires. In a
// DoomLoopLadder passed as configuration, zero means "use the default" (as does
// any other invalid value) and DoomLoopRungDisabled switches the rung off.
type DoomLoopThreshold int

// DoomLoopRungDisabled disables a ladder rung (upstream's `false`).
const DoomLoopRungDisabled DoomLoopThreshold = -1

func (t DoomLoopThreshold) enabled() bool { return t >= 1 }

// DoomLoopLadder holds the streak threshold for each action. When several rungs
// are crossed the strongest wins (stop > block > escalate > steer > observe).
// Thresholds compare with >=, so a verdict fires on every record at or past a
// rung.
type DoomLoopLadder struct {
	Observe  DoomLoopThreshold
	Steer    DoomLoopThreshold
	Escalate DoomLoopThreshold
	Block    DoomLoopThreshold
	Stop     DoomLoopThreshold
}

// DoomLoopEscalationConfig says what the escalate rung does. At least one of
// Model, Advisor, or AdvisorParameters must be set for the rung to do anything.
type DoomLoopEscalationConfig struct {
	// Model is the slug to run the next turn on, for one request only.
	Model string
	// Advisor forces an openrouter:advisor consult on the next turn, using
	// default parameters (upstream's `advisor: true`).
	Advisor bool
	// AdvisorParameters, when non-nil, enables the advisor and is merged over
	// its default parameters (upstream's `advisor: {...}`).
	AdvisorParameters map[string]any
	// MaxEscalations caps how many times the conversation may escalate. Values
	// below 1 mean DefaultMaxEscalations.
	MaxEscalations int
}

// DoomLoopTextOptions tunes text-loop detection. Nil fields use the defaults.
type DoomLoopTextOptions struct {
	// Enabled is the master switch for both text detectors. Default true.
	Enabled *bool
	// MaxPeriodTokens is the longest repeating block searched for. Default 16.
	MaxPeriodTokens *int
	// MinRepeats is the minimum consecutive repeats of a block. Default 4.
	MinRepeats *int
	// MinCoveredTokens is the minimum tokens covered in total. Default 12.
	MinCoveredTokens *int
	// MaxWindowTokens limits scanning to the trailing tokens. Default 400;
	// zero or less scans everything.
	MaxWindowTokens *int
}

// DoomLoopOption is the doom-loop setting of a run: DoomLoopEnabled(true) for
// all defaults, or a DoomLoopConfig (by value or pointer). Nil, a nil
// *DoomLoopConfig, and DoomLoopEnabled(false) leave detection off.
type DoomLoopOption interface{ isDoomLoopOption() }

// DoomLoopEnabled is the boolean form of DoomLoopOption.
type DoomLoopEnabled bool

// DoomLoopConfig configures doom-loop detection. The zero value is equivalent
// to DoomLoopEnabled(true).
type DoomLoopConfig struct {
	Ladder DoomLoopLadder
	// Text tunes text-loop detection; nil uses the defaults. Set Text.Enabled
	// to false to disable it (upstream's `text: false`).
	Text *DoomLoopTextOptions
	// Escalation configures the escalate rung. Nil leaves it unconfigured.
	Escalation *DoomLoopEscalationConfig
}

func (DoomLoopEnabled) isDoomLoopOption() {}
func (DoomLoopConfig) isDoomLoopOption()  {}

// DoomLoopStreak is a consecutive-repetition counter for one identity.
type DoomLoopStreak struct {
	Fingerprint string `json:"fingerprint"`
	Streak      int    `json:"streak"`
	// RoundFingerprints is the full fingerprint set of the tool's last round,
	// present only when that round had more than one distinct call. Never
	// present on text streaks.
	RoundFingerprints []string `json:"roundFingerprints,omitempty"`
	// CallStreaks maps each fingerprint of the last round to the number of
	// consecutive rounds that exact call was issued in. Absent when it carries
	// nothing beyond RoundFingerprints and Streak. Never present on text
	// streaks.
	CallStreaks map[string]int `json:"callStreaks,omitempty"`
}

// DoomLoopState is the plain-JSON detector state persisted in conversation
// state, so a resumed doom loop is still a doom loop.
//
// Decoding is lenient by design: malformed parts are dropped rather than
// reported, because corrupt detector state must never take down a resumed run.
type DoomLoopState struct {
	// Tools holds per-tool streaks keyed by tool name.
	Tools map[string]DoomLoopStreak `json:"tools"`
	// Text is the cross-step assistant-text streak.
	Text *DoomLoopStreak `json:"text,omitempty"`
	// StopVerdict is the verdict that condemned the run. Engine-owned.
	StopVerdict *DoomLoopVerdict `json:"stopVerdict,omitempty"`
	// PendingSteer is guidance queued but not yet injected. Engine-owned.
	PendingSteer []string `json:"pendingSteer,omitempty"`
	// EscalationsUsed counts escalations against MaxEscalations.
	EscalationsUsed int `json:"escalationsUsed,omitempty"`
}

// DoomLoopSerializedState is the upstream name for DoomLoopState.
type DoomLoopSerializedState = DoomLoopState

// UnmarshalJSON decodes persisted state leniently; see DoomLoopState.
func (s *DoomLoopState) UnmarshalJSON(data []byte) error {
	value, err := decodeKeyMaterialJSON(data)
	if err != nil {
		return err
	}
	if value == nil {
		return nil // the encoding/json convention for null
	}
	record, ok := value.(map[string]any)
	if !ok {
		log.Printf("[DoomLoop] Ignoring invalid persisted doom-loop state")
		*s = DoomLoopState{}
		return nil
	}
	*s = decodeDoomLoopState(record)
	return nil
}

// LoopKeyFunc computes the key material that identifies one call of a tool for
// doom-loop detection. Return a focused subset of the arguments for a precise
// identity, or nil to exempt this call. An error (or panic) falls back to the
// full arguments. It must be deterministic.
type LoopKeyFunc func(args map[string]any) (any, error)

// LoopKeyResolutionKind discriminates LoopKeyResolution.
type LoopKeyResolutionKind string

const (
	// LoopKeyExempt means the call takes no part in detection.
	LoopKeyExempt LoopKeyResolutionKind = "exempt"
	// LoopKeyResolved means KeyMaterial is the declared identity.
	LoopKeyResolved LoopKeyResolutionKind = "key"
	// LoopKeyFallback means the declaration was unusable: KeyMaterial is the
	// full arguments and Warning says why.
	LoopKeyFallback LoopKeyResolutionKind = "fallback"
)

// LoopKeyResolution is the outcome of ResolveLoopKeyMaterial.
type LoopKeyResolution struct {
	Kind        LoopKeyResolutionKind
	KeyMaterial any
	Warning     string
	// FullArguments is true when KeyMaterial is the arguments map itself, so
	// retrying with the full arguments could not help.
	FullArguments bool
}

const (
	// DefaultMaxEscalations is the escalation budget when none is configured.
	DefaultMaxEscalations = 2
	// MaxCanonicalizeDepth is the nesting depth CanonicalizeKeyMaterial accepts.
	MaxCanonicalizeDepth = 64
)

// DefaultDoomLoopLadder returns the default ladder: observe at 2 consecutive
// identical rounds, block at 3, stop at 6; steer and escalate are off.
func DefaultDoomLoopLadder() DoomLoopLadder {
	return DoomLoopLadder{
		Observe:  2,
		Steer:    DoomLoopRungDisabled,
		Escalate: DoomLoopRungDisabled,
		Block:    3,
		Stop:     6,
	}
}

// ResolvedEscalationConfig is an escalation config with the budget resolved.
// Advisor is true whenever the advisor is enabled, with or without parameters.
type ResolvedEscalationConfig struct {
	Model             string
	Advisor           bool
	AdvisorParameters map[string]any
	MaxEscalations    int
}

// ResolvedDoomLoopTextOptions is DoomLoopTextOptions with defaults applied.
type ResolvedDoomLoopTextOptions struct {
	Enabled          bool
	MaxPeriodTokens  int
	MinRepeats       int
	MinCoveredTokens int
	MaxWindowTokens  int
}

// ResolvedDoomLoopConfig is the fully resolved config used by the monitor.
// Every ladder rung is either >= 1 or DoomLoopRungDisabled.
type ResolvedDoomLoopConfig struct {
	Ladder DoomLoopLadder
	Text   ResolvedDoomLoopTextOptions
	// Escalation is nil when no recovery mechanism is configured.
	Escalation *ResolvedEscalationConfig
}

func sanitizeThreshold(value, fallback DoomLoopThreshold) DoomLoopThreshold {
	if value == DoomLoopRungDisabled || value.enabled() {
		return value
	}
	return fallback
}

// warnOnLadderHazards warns about ladders that are accepted but probably not
// what the caller meant: block without stop, and rungs that can never fire.
func warnOnLadderHazards(ladder DoomLoopLadder) {
	if ladder.Block.enabled() && !ladder.Stop.enabled() {
		log.Printf("[DoomLoop] ladder has block enabled with stop disabled: a model that keeps " +
			"re-issuing a blocked call loops indefinitely (each blocked round still costs a " +
			"model request). Bound the run with StopWhen, or enable the stop rung.")
	}
	rungs := []struct {
		name      DoomLoopAction
		threshold DoomLoopThreshold
	}{
		{DoomLoopActionObserve, ladder.Observe},
		{DoomLoopActionSteer, ladder.Steer},
		{DoomLoopActionEscalate, ladder.Escalate},
		{DoomLoopActionBlock, ladder.Block},
		{DoomLoopActionStop, ladder.Stop},
	}
	for i, weak := range rungs {
		if !weak.threshold.enabled() {
			continue
		}
		for _, strong := range rungs[i+1:] {
			if strong.threshold.enabled() && weak.threshold >= strong.threshold {
				log.Printf("[DoomLoop] ladder rung %q (%d) can never fire: stronger rung %q (%d) "+
					"already wins at that streak (strongest crossed rung is applied).",
					weak.name, weak.threshold, strong.name, strong.threshold)
				break // one warning per dead rung is enough
			}
		}
	}
}

// ResolveDoomLoopOption normalizes a doom-loop option, logging a warning for
// configurations that are probably mistakes. It returns nil when detection is
// off, which is the default.
func ResolveDoomLoopOption(option DoomLoopOption) *ResolvedDoomLoopConfig {
	var config DoomLoopConfig
	switch o := option.(type) {
	case DoomLoopEnabled:
		if !o {
			return nil
		}
	case DoomLoopConfig:
		config = o
	case *DoomLoopConfig:
		if o == nil {
			return nil
		}
		config = *o
	default:
		return nil
	}

	defaults := DefaultDoomLoopLadder()
	ladder := DoomLoopLadder{
		Observe:  sanitizeThreshold(config.Ladder.Observe, defaults.Observe),
		Steer:    sanitizeThreshold(config.Ladder.Steer, defaults.Steer),
		Escalate: sanitizeThreshold(config.Ladder.Escalate, defaults.Escalate),
		Block:    sanitizeThreshold(config.Ladder.Block, defaults.Block),
		Stop:     sanitizeThreshold(config.Ladder.Stop, defaults.Stop),
	}
	warnOnLadderHazards(ladder)

	// Escalation is usable only when the config names a mechanism. A rung
	// without a mechanism, or the reverse, is probably a mistake.
	var escalation *ResolvedEscalationConfig
	if in := config.Escalation; in != nil && (in.Model != "" || in.Advisor || in.AdvisorParameters != nil) {
		escalation = &ResolvedEscalationConfig{
			Model:             in.Model,
			Advisor:           in.Advisor || in.AdvisorParameters != nil,
			AdvisorParameters: in.AdvisorParameters,
			MaxEscalations:    in.MaxEscalations,
		}
		if escalation.MaxEscalations < 1 {
			escalation.MaxEscalations = DefaultMaxEscalations
		}
		if !ladder.Escalate.enabled() {
			log.Printf("[DoomLoop] escalation config provided but the escalate ladder rung is disabled; " +
				"set Ladder.Escalate to a streak threshold for recovery to trigger.")
		}
	} else if ladder.Escalate.enabled() {
		log.Printf("[DoomLoop] Ladder.Escalate is enabled but no escalation config (model/advisor) was " +
			"provided; the rung is skipped and verdicts fall through to weaker rungs.")
	}

	return &ResolvedDoomLoopConfig{
		Ladder:     ladder,
		Text:       resolveDoomLoopTextOptions(config.Text),
		Escalation: escalation,
	}
}

func resolveDoomLoopTextOptions(options *DoomLoopTextOptions) ResolvedDoomLoopTextOptions {
	if options == nil {
		options = &DoomLoopTextOptions{}
	}
	return ResolvedDoomLoopTextOptions{
		Enabled:          valueOr(options.Enabled, true),
		MaxPeriodTokens:  valueOr(options.MaxPeriodTokens, 16),
		MinRepeats:       valueOr(options.MinRepeats, 4),
		MinCoveredTokens: valueOr(options.MinCoveredTokens, 12),
		MaxWindowTokens:  valueOr(options.MaxWindowTokens, 400),
	}
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

// loopKeyFallbackError carries a complete fallback warning out of a
// LoopKeyFunc built by LoopKeyFields.
type loopKeyFallbackError struct{ warning string }

func (e *loopKeyFallbackError) Error() string { return e.warning }

// LoopKeyFields returns a LoopKeyFunc identifying a call by the named argument
// fields (upstream's field-array loopKey). Fields missing from a call are
// skipped. An empty list, or a call with none of the fields, would give every
// call the same identity, so both fall back to the full arguments.
func LoopKeyFields(fields ...string) LoopKeyFunc {
	fields = slices.Clone(fields)
	return func(args map[string]any) (any, error) {
		if len(fields) == 0 {
			return nil, &loopKeyFallbackError{"loopKey is an empty field list, which would give every " +
				"call to this tool the same identity; falling back to full arguments. Mark the tool " +
				"loop-exempt to exempt it."}
		}
		subset := make(map[string]any, len(fields))
		for _, field := range fields {
			if value, ok := args[field]; ok {
				subset[field] = value
			}
		}
		if len(subset) == 0 {
			return nil, &loopKeyFallbackError{fmt.Sprintf("loopKey fields [%s] are all absent from the "+
				"arguments, which would give every call the same identity; falling back to full arguments.",
				strings.Join(fields, ", "))}
		}
		return subset, nil
	}
}

// ResolveLoopKeyMaterial resolves a tool's loop-key declaration against one
// call's validated arguments:
//
//   - exempt: the tool is statically exempt (upstream's `loopKey: false`).
//   - nil loopKey: the full arguments are the identity.
//   - otherwise loopKey is called. A nil result (including a typed nil) exempts
//     this call; an error or panic falls back to the full arguments.
//
// Nil args are treated as an empty object. It never panics.
func ResolveLoopKeyMaterial(loopKey LoopKeyFunc, exempt bool, args map[string]any) LoopKeyResolution {
	if exempt {
		return LoopKeyResolution{Kind: LoopKeyExempt}
	}
	if args == nil {
		args = map[string]any{}
	}
	if loopKey == nil {
		return LoopKeyResolution{Kind: LoopKeyResolved, KeyMaterial: args, FullArguments: true}
	}
	result, err := callLoopKey(loopKey, args)
	if err != nil {
		warning := fmt.Sprintf("loopKey threw (%v); falling back to full arguments", err)
		var fallback *loopKeyFallbackError
		if errors.As(err, &fallback) {
			warning = fallback.warning
		}
		return LoopKeyResolution{Kind: LoopKeyFallback, KeyMaterial: args, Warning: warning, FullArguments: true}
	}
	if isNilValue(result) {
		return LoopKeyResolution{Kind: LoopKeyExempt}
	}
	resultRef, ok := referenceOf(result)
	argsRef, _ := referenceOf(args)
	return LoopKeyResolution{
		Kind:          LoopKeyResolved,
		KeyMaterial:   result,
		FullArguments: ok && resultRef == argsRef,
	}
}

func callLoopKey(loopKey LoopKeyFunc, args map[string]any) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return loopKey(args)
}

func isNilValue(value any) bool {
	if value == nil {
		return true
	}
	switch rv := reflect.ValueOf(value); rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Pointer, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

// CanonicalizeKeyMaterial returns the RFC 8785 (JCS) canonical JSON of value:
// object keys sorted by UTF-16 code units, and strings and numbers serialized
// as ECMAScript's JSON.stringify does. It is the cross-port contract, so
// encoding/json must not be substituted for it.
//
// Values follow the JSON data model; other Go types are converted through
// encoding/json first. Functions and channels are dropped from objects and
// become null elsewhere. A lone surrogate, which a Go string can only hold in
// its three-byte WTF-8 form, is escaped as \udXXX; other invalid UTF-8 becomes
// U+FFFD.
//
// It returns an error for values RFC 8785 cannot represent (NaN, infinities,
// *big.Int, and Go integers a float64 cannot hold), for circular references,
// and for nesting deeper than MaxCanonicalizeDepth.
func CanonicalizeKeyMaterial(value any) (canonical string, err error) {
	defer func() {
		// A MarshalJSON method in computed key material is caller code.
		if r := recover(); r != nil {
			canonical, err = "", fmt.Errorf("cannot canonicalize key material for doom-loop fingerprinting: panic: %v", r)
		}
	}()
	c := canonicalizer{seen: map[reference]struct{}{}}
	if err := c.write(value, 0); err != nil {
		return "", err
	}
	return c.out.String(), nil
}

type canonicalizer struct {
	out  strings.Builder
	seen map[reference]struct{}
}

// reference identifies a map, slice, or pointer by address, standing in for
// JavaScript object identity.
type reference struct {
	kind reflect.Type
	ptr  uintptr
	len  int
}

func referenceOf(value any) (reference, bool) {
	if value == nil {
		return reference{}, false
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Map, reflect.Pointer:
		return reference{kind: rv.Type(), ptr: rv.Pointer()}, !rv.IsNil()
	case reflect.Slice:
		// Empty slices may share an address.
		return reference{kind: rv.Type(), ptr: rv.Pointer(), len: rv.Len()}, rv.Len() > 0
	default:
		return reference{}, false
	}
}

// goNumber is a number literal produced by marshaling a Go value. Unlike a
// number parsed from JSON, an integer that float64 cannot hold is rejected
// rather than rounded onto its neighbor.
type goNumber string

func (c *canonicalizer) write(value any, depth int) error {
	if depth > MaxCanonicalizeDepth {
		return fmt.Errorf("cannot canonicalize key material nested deeper than %d levels for doom-loop fingerprinting", MaxCanonicalizeDepth)
	}
	switch v := value.(type) {
	case nil:
		c.out.WriteString("null")
		return nil
	case bool:
		c.out.WriteString(strconv.FormatBool(v))
		return nil
	case string:
		writeJCSString(&c.out, v)
		return nil
	case float64:
		return c.writeNumber(v)
	case float32:
		return c.writeLiteral(strconv.FormatFloat(float64(v), 'g', -1, 32))
	case int:
		return c.writeInteger(strconv.Itoa(v))
	case int64:
		return c.writeInteger(strconv.FormatInt(v, 10))
	case uint64:
		return c.writeInteger(strconv.FormatUint(v, 10))
	case json.Number:
		return c.writeLiteral(string(v))
	case goNumber:
		if strings.ContainsAny(string(v), ".eE") {
			return c.writeLiteral(string(v))
		}
		return c.writeInteger(string(v))
	case *big.Int, big.Int:
		return errors.New("cannot canonicalize bigint for doom-loop fingerprinting: RFC 8785 has no representation (convert to string or number in loopKey)")
	case json.RawMessage:
		if v == nil {
			return c.write(nil, depth)
		}
		decoded, err := decodeKeyMaterialJSON(v)
		if err != nil {
			return err
		}
		return c.write(decoded, depth)
	case []any:
		return c.enter(value, func() error { return c.writeArray(v, depth) })
	case map[string]any:
		return c.enter(value, func() error { return c.writeObject(v, depth) })
	}
	if !isJSONRepresentable(value) {
		c.out.WriteString("null")
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("cannot canonicalize key material for doom-loop fingerprinting: %w", err)
	}
	p := jsonParser{src: string(encoded), goNumbers: true}
	return c.write(p.value(), depth)
}

func (c *canonicalizer) enter(value any, body func() error) error {
	ref, ok := referenceOf(value)
	if !ok {
		return body()
	}
	if _, circular := c.seen[ref]; circular {
		return errors.New("cannot canonicalize circular key material for doom-loop fingerprinting")
	}
	c.seen[ref] = struct{}{}
	defer delete(c.seen, ref)
	return body()
}

func (c *canonicalizer) writeArray(items []any, depth int) error {
	c.out.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			c.out.WriteByte(',')
		}
		if err := c.write(item, depth+1); err != nil {
			return err
		}
	}
	c.out.WriteByte(']')
	return nil
}

func (c *canonicalizer) writeObject(record map[string]any, depth int) error {
	keys := make([]string, 0, len(record))
	for key, entry := range record {
		if isJSONRepresentable(entry) {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, compareUTF16)
	c.out.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			c.out.WriteByte(',')
		}
		writeJCSString(&c.out, key)
		c.out.WriteByte(':')
		if err := c.write(record[key], depth+1); err != nil {
			return err
		}
	}
	c.out.WriteByte('}')
	return nil
}

func isJSONRepresentable(value any) bool {
	if value == nil {
		return true
	}
	kind := reflect.TypeOf(value).Kind()
	return kind != reflect.Func && kind != reflect.Chan
}

func (c *canonicalizer) writeLiteral(literal string) error {
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return fmt.Errorf("cannot canonicalize number %q for doom-loop fingerprinting: %w", literal, err)
	}
	return c.writeNumber(f)
}

func (c *canonicalizer) writeInteger(literal string) error {
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return fmt.Errorf("cannot canonicalize number %q for doom-loop fingerprinting: %w", literal, err)
	}
	if strconv.FormatFloat(f, 'f', -1, 64) != literal && literal != "-0" {
		return fmt.Errorf("cannot canonicalize integer %s for doom-loop fingerprinting: it exceeds float64 precision (convert to string in loopKey)", literal)
	}
	return c.writeNumber(f)
}

// writeNumber writes f as ECMAScript's Number::toString does.
func (c *canonicalizer) writeNumber(f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return errors.New("cannot canonicalize non-finite number (NaN/Infinity) for doom-loop fingerprinting: RFC 8785 has no representation")
	}
	if f == 0 {
		c.out.WriteByte('0') // including negative zero
		return nil
	}
	if f < 0 {
		c.out.WriteByte('-')
		f = -f
	}
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	exp, _ := strconv.Atoi(exponent)
	point := exp + 1 // position of the decimal point relative to digits
	switch {
	case point >= len(digits) && point <= 21:
		c.out.WriteString(digits + strings.Repeat("0", point-len(digits)))
	case point > 0 && point <= 21:
		c.out.WriteString(digits[:point] + "." + digits[point:])
	case point > -6 && point <= 0:
		c.out.WriteString("0." + strings.Repeat("0", -point) + digits)
	default:
		c.out.WriteString(mantissa + "e")
		if exp >= 0 {
			c.out.WriteByte('+')
		}
		c.out.WriteString(strconv.Itoa(exp))
	}
	return nil
}

// decodeWTF8 decodes the first code point of s, including a lone surrogate in
// its three-byte WTF-8 form. Other invalid bytes yield U+FFFD with size 1.
func decodeWTF8(s string) (rune, int) {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size == 1 && len(s) >= 3 &&
		s[0] == 0xED && s[1]&0xE0 == 0xA0 && s[2]&0xC0 == 0x80 {
		return 0xD000 | rune(s[1]&0x3F)<<6 | rune(s[2]&0x3F), 3
	}
	return r, size
}

// appendWTF8 is utf8.AppendRune, but keeps surrogates.
func appendWTF8(b []byte, r rune) []byte {
	if isSurrogate(r) {
		return append(b, 0xE0|byte(r>>12), 0x80|byte(r>>6)&0x3F, 0x80|byte(r)&0x3F)
	}
	return utf8.AppendRune(b, r)
}

func isSurrogate(r rune) bool     { return r >= 0xD800 && r <= 0xDFFF }
func isHighSurrogate(r rune) bool { return r >= 0xD800 && r <= 0xDBFF }
func isLowSurrogate(r rune) bool  { return r >= 0xDC00 && r <= 0xDFFF }

func joinSurrogates(high, low rune) rune {
	return (high-0xD800)<<10 | (low - 0xDC00) + 0x10000
}

func writeJCSString(out *strings.Builder, s string) {
	const hexDigits = "0123456789abcdef"
	out.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := decodeWTF8(s[i:])
		i += size
		if isHighSurrogate(r) {
			if low, lowSize := decodeWTF8(s[i:]); isLowSurrogate(low) {
				r = joinSurrogates(r, low)
				i += lowSize
			}
		}
		switch {
		case r == '"' || r == '\\':
			out.WriteByte('\\')
			out.WriteByte(byte(r))
		case r == '\b':
			out.WriteString(`\b`)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\f':
			out.WriteString(`\f`)
		case r == '\r':
			out.WriteString(`\r`)
		case r < 0x20 || isSurrogate(r):
			out.WriteString(`\u`)
			for shift := 12; shift >= 0; shift -= 4 {
				out.WriteByte(hexDigits[r>>shift&0xF])
			}
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('"')
}

// compareUTF16 orders strings by UTF-16 code units, as JavaScript's sort does.
// That differs from byte order only between astral characters and
// U+E000..U+FFFF.
func compareUTF16(a, b string) int {
	for a != "" && b != "" {
		ra, sizeA := decodeWTF8(a)
		rb, sizeB := decodeWTF8(b)
		if ra != rb {
			if ra > 0xFFFF || rb > 0xFFFF {
				return slices.Compare(utf16Units(a), utf16Units(b))
			}
			return cmp.Compare(ra, rb)
		}
		a, b = a[sizeA:], b[sizeB:]
	}
	return cmp.Compare(len(a), len(b))
}

func utf16Units(s string) []rune {
	var units []rune
	for s != "" {
		r, size := decodeWTF8(s)
		if r > 0xFFFF {
			units = append(units, 0xD800+(r-0x10000)>>10, 0xDC00+(r-0x10000)&0x3FF)
		} else {
			units = append(units, r)
		}
		s = s[size:]
	}
	return units
}

// decodeKeyMaterialJSON decodes JSON the way JSON.parse does where that is
// visible in a fingerprint and encoding/json differs: lone surrogate escapes
// are kept (as WTF-8) instead of becoming U+FFFD, and out-of-range numbers
// become infinities (which are then rejected) instead of failing the decode.
func decodeKeyMaterialJSON(data []byte) (any, error) {
	if !json.Valid(data) {
		return nil, errors.New("invalid JSON key material")
	}
	p := jsonParser{src: string(data)}
	return p.value(), nil
}

// jsonParser parses text already known to be valid JSON.
type jsonParser struct {
	src       string
	pos       int
	goNumbers bool
}

func (p *jsonParser) next() byte {
	for {
		switch ch := p.src[p.pos]; ch {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return ch
		}
	}
}

func (p *jsonParser) value() any {
	switch p.next() {
	case '{':
		object := map[string]any{}
		p.pos++
		for p.next() != '}' {
			if p.src[p.pos] == ',' {
				p.pos++
				p.next()
			}
			key := p.string()
			p.next()
			p.pos++ // colon
			object[key] = p.value()
		}
		p.pos++
		return object
	case '[':
		array := []any{}
		p.pos++
		for p.next() != ']' {
			if p.src[p.pos] == ',' {
				p.pos++
			}
			array = append(array, p.value())
		}
		p.pos++
		return array
	case '"':
		return p.string()
	case 't':
		p.pos += len("true")
		return true
	case 'f':
		p.pos += len("false")
		return false
	case 'n':
		p.pos += len("null")
		return nil
	}
	start := p.pos
	for p.pos < len(p.src) && strings.IndexByte("+-.0123456789eE", p.src[p.pos]) >= 0 {
		p.pos++
	}
	literal := p.src[start:p.pos]
	if p.goNumbers {
		return goNumber(literal)
	}
	f, _ := strconv.ParseFloat(literal, 64) // out of range yields an infinity
	return f
}

func (p *jsonParser) string() string {
	p.pos++ // opening quote
	start := p.pos
	for p.src[p.pos] != '"' && p.src[p.pos] != '\\' {
		p.pos++
	}
	if p.src[p.pos] == '"' {
		p.pos++
		return p.src[start : p.pos-1]
	}
	out := []byte(p.src[start:p.pos])
	for {
		ch := p.src[p.pos]
		p.pos++
		if ch == '"' {
			return string(out)
		}
		if ch != '\\' {
			out = append(out, ch)
			continue
		}
		escape := p.src[p.pos]
		p.pos++
		switch escape {
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			r := p.hex4()
			if isHighSurrogate(r) && strings.HasPrefix(p.src[p.pos:], `\u`) {
				resume := p.pos
				p.pos += 2
				if low := p.hex4(); isLowSurrogate(low) {
					r = joinSurrogates(r, low)
				} else {
					p.pos = resume
				}
			}
			out = appendWTF8(out, r)
		default: // quote, backslash, slash
			out = append(out, escape)
		}
	}
}

func (p *jsonParser) hex4() rune {
	unit, _ := strconv.ParseUint(p.src[p.pos:p.pos+4], 16, 16)
	p.pos += 4
	return rune(unit)
}

func sha256Hex(canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// FingerprintKeyMaterial returns sha256(utf8(jcs(keyMaterial))) as lowercase
// hex. It fails when CanonicalizeKeyMaterial does.
func FingerprintKeyMaterial(keyMaterial any) (string, error) {
	canonical, err := CanonicalizeKeyMaterial(keyMaterial)
	if err != nil {
		return "", err
	}
	return sha256Hex(canonical), nil
}

// FingerprintToolCall returns sha256(utf8(toolName + "\n" + jcs(keyMaterial)))
// as lowercase hex. The tool name participates so that two tools called with
// equal arguments never share a fingerprint.
func FingerprintToolCall(toolName string, keyMaterial any) (string, error) {
	canonical, err := CanonicalizeKeyMaterial(keyMaterial)
	if err != nil {
		return "", err
	}
	return sha256Hex(toolName + "\n" + canonical), nil
}

// extractServerToolIdentity returns the tool name ("server:<type>") and call
// identity echoed on a server-tool output item: every field except volatile
// per-invocation ones and the result payload. ok is false for client items
// (message, reasoning, function_call) and for items with no identifying field.
func extractServerToolIdentity(item ServerToolResultItem) (toolName string, identity map[string]any, ok bool) {
	encoded, err := json.Marshal(item)
	if err != nil {
		log.Printf("[DoomLoop] could not read a server-tool item; skipping detection for it: %v", err)
		return "", nil, false
	}
	decoded, err := decodeKeyMaterialJSON(encoded)
	if err != nil {
		return "", nil, false
	}
	identity, _ = decoded.(map[string]any)
	itemType, _ := identity["type"].(string)
	switch itemType {
	case "", "message", "reasoning", "function_call":
		return "", nil, false
	}
	for _, key := range []string{"id", "type", "status", "output", "result", "results", "error"} {
		delete(identity, key)
	}
	if len(identity) == 0 {
		return "", nil, false
	}
	return "server:" + itemType, identity, true
}

// TextRepetitionResult describes a repeating token block at the tail of a
// response.
type TextRepetitionResult struct {
	// Repeats is the number of consecutive repeats; it feeds the ladder.
	Repeats int
	// PeriodTokens is the block length in whitespace-delimited tokens.
	PeriodTokens int
	// CoveredTokens is Repeats × PeriodTokens.
	CoveredTokens int
	// Sample is the repeating block itself.
	Sample string
}

// DetectTextRepetition finds a token block repeating at the tail of text, or
// returns nil. Only the trailing 64 UTF-16 units per window token are examined.
// Ties on covered tokens prefer the smallest period. Blocks must repeat
// exactly: paraphrased loops are not detected. Nil options use the defaults;
// options.Enabled is not consulted.
func DetectTextRepetition(text string, options *DoomLoopTextOptions) *TextRepetitionResult {
	return detectTextRepetition(text, resolveDoomLoopTextOptions(options))
}

func detectTextRepetition(text string, options ResolvedDoomLoopTextOptions) *TextRepetitionResult {
	tokens := strings.FieldsFunc(trailingUTF16(text, options.MaxWindowTokens*64), isJSSpace)
	if window := options.MaxWindowTokens; window > 0 && len(tokens) > window {
		tokens = tokens[len(tokens)-window:]
	}
	n := len(tokens)
	if n < max(options.MinCoveredTokens, 2) {
		return nil
	}

	var best *TextRepetitionResult
	for period := 1; period <= min(options.MaxPeriodTokens, n/2); period++ {
		block := tokens[n-period:]
		repeats := 1
		for start := n - 2*period; start >= 0 && slices.Equal(tokens[start:start+period], block); start -= period {
			repeats++
		}
		covered := repeats * period
		if repeats >= options.MinRepeats && covered >= options.MinCoveredTokens &&
			(best == nil || covered > best.CoveredTokens) {
			best = &TextRepetitionResult{
				Repeats:       repeats,
				PeriodTokens:  period,
				CoveredTokens: covered,
				Sample:        strings.Join(block, " "),
			}
		}
	}
	return best
}

// trailingUTF16 returns the last budget UTF-16 code units of text. A budget
// that splits an astral character keeps its low surrogate, as upstream does, so
// that the truncated first token cannot equal a whole one.
func trailingUTF16(text string, budget int) string {
	if budget <= 0 || len(text) <= budget {
		return text // UTF-8 is never shorter than UTF-16
	}
	start := len(text)
	for start > 0 && budget > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:start])
		start -= size
		budget--
		if r > 0xFFFF {
			if budget == 0 {
				low := appendWTF8(nil, 0xDC00+(r-0x10000)&0x3FF)
				return string(low) + text[start+size:]
			}
			budget--
		}
	}
	return text[start:]
}

// isJSSpace matches JavaScript's \s, which unlike unicode.IsSpace excludes
// U+0085 and includes U+FEFF.
func isJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// resolveLadderAction maps a streak onto the strongest crossed rung, or "" when
// none is crossed. allowBlock is false for text and server-tool verdicts, where
// there is nothing left to block; allowEscalate is false when no escalation is
// configured or its budget is spent. Either way the streak falls through to the
// weaker rungs.
func resolveLadderAction(ladder DoomLoopLadder, streak int, allowBlock, allowEscalate bool) DoomLoopAction {
	meets := func(threshold DoomLoopThreshold) bool {
		return threshold.enabled() && streak >= int(threshold)
	}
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
	default:
		return ""
	}
}

// maxPersistedCount bounds counts read from persisted JSON so that converting
// and incrementing them cannot overflow an int.
const maxPersistedCount = min(1<<53, math.MaxInt-1)

func floorCount(value any) (int, bool) {
	f, ok := value.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return int(min(max(math.Floor(f), -maxPersistedCount), maxPersistedCount)), true
}

func decodeDoomLoopState(record map[string]any) DoomLoopState {
	state := DoomLoopState{Tools: map[string]DoomLoopStreak{}}
	tools, _ := record["tools"].(map[string]any)
	for name, value := range tools {
		if entry, ok := decodeDoomLoopStreak(value); ok {
			state.Tools[name] = entry
		}
	}
	if text, ok := decodeDoomLoopStreak(record["text"]); ok {
		state.Text = &DoomLoopStreak{Fingerprint: text.Fingerprint, Streak: text.Streak}
	}
	if verdict, ok := record["stopVerdict"].(map[string]any); ok {
		detector, _ := verdict["detector"].(string)
		action, _ := verdict["action"].(string)
		state.StopVerdict = &DoomLoopVerdict{
			Detector: DoomLoopDetectorKind(detector),
			Action:   DoomLoopAction(action),
		}
		state.StopVerdict.Streak, _ = floorCount(verdict["streak"])
		state.StopVerdict.Fingerprint, _ = verdict["fingerprint"].(string)
		state.StopVerdict.ToolName, _ = verdict["toolName"].(string)
		state.StopVerdict.Message, _ = verdict["message"].(string)
	}
	pending, _ := record["pendingSteer"].([]any)
	for _, value := range pending {
		if message, ok := value.(string); ok {
			state.PendingSteer = append(state.PendingSteer, message)
		}
	}
	if used, ok := floorCount(record["escalationsUsed"]); ok {
		state.EscalationsUsed = max(used, 0)
	}
	return state
}

func decodeDoomLoopStreak(value any) (DoomLoopStreak, bool) {
	record, _ := value.(map[string]any)
	fingerprint, hasFingerprint := record["fingerprint"].(string)
	streak, hasStreak := floorCount(record["streak"])
	if !hasFingerprint || !hasStreak {
		return DoomLoopStreak{}, false
	}
	entry := DoomLoopStreak{Fingerprint: fingerprint, Streak: streak}
	// A malformed set degrades to the lone fingerprint, it does not drop the
	// entry; a malformed count does not poison its neighbors.
	set, _ := record["roundFingerprints"].([]any)
	for _, value := range set {
		member, ok := value.(string)
		if !ok {
			entry.RoundFingerprints = nil
			break
		}
		entry.RoundFingerprints = append(entry.RoundFingerprints, member)
	}
	counts, _ := record["callStreaks"].(map[string]any)
	for call, value := range counts {
		if count, ok := floorCount(value); ok && count >= 1 {
			if entry.CallStreaks == nil {
				entry.CallStreaks = map[string]int{}
			}
			entry.CallStreaks[call] = count
		}
	}
	return entry, true
}

// doomLoopEntry is one tool's in-memory streak: the persisted shape plus state
// that is meaningful only within one run.
type doomLoopEntry struct {
	fingerprint string
	streak      int
	// roundFingerprints is the round's complete declared set, sorted; the lone
	// fingerprint for an undeclared round.
	roundFingerprints []string
	// callStreaks holds this round's per-call counts, for recorded calls only.
	callStreaks map[string]int

	// round is the round of the latest record; hasRound is false for restored
	// entries, whose first record always opens a new round.
	round    int
	hasRound bool
	// seen holds the fingerprints already recorded in this round.
	seen map[string]struct{}
	// The previous round's set, streak, and per-call counts, fixed at the round
	// transition so arrival order within a round cannot affect a score. priorSet
	// is nil when there was no previous round.
	priorSet         []string
	priorStreak      int
	priorCallStreaks map[string]int
}

// callStreaksReconstructible reports whether the per-call counts say nothing
// beyond the round set and streak, so they can be omitted when persisting and
// rebuilt exactly on restore. It holds while a fan-out repeats unchanged.
func (e *doomLoopEntry) callStreaksReconstructible() bool {
	if len(e.callStreaks) != len(e.roundFingerprints) {
		return false
	}
	for call, count := range e.callStreaks {
		if count != e.streak || !slices.Contains(e.roundFingerprints, call) {
			return false
		}
	}
	return true
}

func restoreDoomLoopEntry(persisted DoomLoopStreak) *doomLoopEntry {
	entry := &doomLoopEntry{
		fingerprint: persisted.Fingerprint,
		// The blob is caller-writable: a corrupt streak degrades to a sane
		// count instead of holding the guardrail below every rung.
		streak:            min(max(persisted.Streak, 1), 1_000_000),
		roundFingerprints: []string{persisted.Fingerprint},
		callStreaks:       map[string]int{},
	}
	if len(persisted.RoundFingerprints) > 1 {
		entry.roundFingerprints = slices.Clone(persisted.RoundFingerprints)
		slices.SortFunc(entry.roundFingerprints, compareUTF16)
	}
	for call, count := range persisted.CallStreaks {
		if count >= 1 {
			entry.callStreaks[call] = count
		}
	}
	if len(entry.callStreaks) == 0 {
		// Omitted because reconstructible: rebuild for the whole set.
		for _, member := range entry.roundFingerprints {
			entry.callStreaks[member] = entry.streak
		}
	}
	return entry
}

// DoomLoopMonitor is a state machine over the recorded transcript: feed it tool
// calls and assistant texts, get verdicts back. Acting on verdicts (hooks,
// blocking, steering, stopping) is the caller's job.
//
// It is safe for concurrent use, but verdicts depend on recording order: calls
// of one round should be recorded in model-emission order.
type DoomLoopMonitor struct {
	config ResolvedDoomLoopConfig

	mu              sync.Mutex
	tools           map[string]*doomLoopEntry
	text            *DoomLoopStreak
	escalationsUsed int
	declared        *declaredDoomLoopRound
}

type declaredDoomLoopRound struct {
	round        int
	fingerprints map[string][]string
	// memo reuses declare-time fingerprints at record time, so each call is
	// hashed once and keeps the identity it was declared with even if its key
	// material is mutated in between.
	memo map[memoKey]memoEntry
}

type memoKey struct {
	ref      reference
	toolName string
}

type memoEntry struct {
	fingerprint string
	// keyMaterial keeps the referenced memory alive, so its address cannot be
	// reused by other key material while the memo holds it.
	keyMaterial any
}

// NewDoomLoopMonitor returns a monitor for a resolved config, optionally
// restoring persisted state (see Restore). A nil initialState
// (including a nil *DoomLoopState) means none. A nil
// config means detection is off, and returns a nil monitor.
func NewDoomLoopMonitor(config *ResolvedDoomLoopConfig, initialState any) *DoomLoopMonitor {
	if config == nil {
		return nil
	}
	m := &DoomLoopMonitor{config: *config, tools: map[string]*doomLoopEntry{}}
	if !isNilValue(initialState) {
		m.Restore(initialState)
	}
	return m
}

// DoomLoopRoundCall is one call of a round passed to DeclareRound.
type DoomLoopRoundCall struct {
	ToolName    string
	KeyMaterial any
}

// DeclareRound declares every call a round will make, before any is recorded.
// A round's identity is the set of fingerprints a tool was called with; scoring
// that set while it fills would make a superset round transiently match its
// predecessor, blocking real progress depending on emission order.
//
// Skipping it is safe: per-call detection needs no declaration. Calls with
// unhashable key material are left out with a warning. Declare only calls that
// will be recorded, or the round's streak resets when the phantom disappears.
func (m *DoomLoopMonitor) DeclareRound(round int, calls []DoomLoopRoundCall) {
	declared := &declaredDoomLoopRound{
		round:        round,
		fingerprints: map[string][]string{},
		memo:         map[memoKey]memoEntry{},
	}
	for _, call := range calls {
		ref, memoizable := referenceOf(call.KeyMaterial)
		key := memoKey{ref, call.ToolName}
		fingerprint := declared.memo[key].fingerprint
		if !memoizable || fingerprint == "" {
			var err error
			fingerprint, err = FingerprintToolCall(call.ToolName, call.KeyMaterial)
			if err != nil {
				log.Printf("[DoomLoop] could not fingerprint a %q call while declaring round %d; "+
					"excluding it from the round set: %v", call.ToolName, round, err)
				continue
			}
			if memoizable {
				declared.memo[key] = memoEntry{fingerprint, call.KeyMaterial}
			}
		}
		declared.fingerprints[call.ToolName] = append(declared.fingerprints[call.ToolName], fingerprint)
	}
	for toolName, set := range declared.fingerprints {
		slices.Sort(set)
		declared.fingerprints[toolName] = slices.Compact(set)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.declared = declared
}

func (m *DoomLoopMonitor) fingerprint(toolName string, keyMaterial any) (string, error) {
	if ref, ok := referenceOf(keyMaterial); ok {
		m.mu.Lock()
		declared := m.declared
		m.mu.Unlock()
		if declared != nil { // the memo is immutable once published
			if hit, ok := declared.memo[memoKey{ref, toolName}]; ok {
				return hit.fingerprint, nil
			}
		}
	}
	return FingerprintToolCall(toolName, keyMaterial)
}

// CanEscalate reports whether the escalate rung can still fire: a mechanism is
// configured and its budget is not exhausted.
func (m *DoomLoopMonitor) CanEscalate() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.canEscalateLocked()
}

func (m *DoomLoopMonitor) canEscalateLocked() bool {
	return m.config.Escalation != nil && m.escalationsUsed < m.config.Escalation.MaxEscalations
}

// ConsumeEscalation spends one escalation. Call it when the recovery is
// actually applied, not when the verdict is reported.
func (m *DoomLoopMonitor) ConsumeEscalation() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.escalationsUsed++
}

// State returns a deep copy of the persistable detector state. StopVerdict and
// PendingSteer belong to the engine, which fills them in before saving.
func (m *DoomLoopMonitor) State() DoomLoopState {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := DoomLoopState{
		Tools:           make(map[string]DoomLoopStreak, len(m.tools)),
		EscalationsUsed: m.escalationsUsed,
	}
	for name, entry := range m.tools {
		persisted := DoomLoopStreak{Fingerprint: entry.fingerprint, Streak: entry.streak}
		if len(entry.roundFingerprints) > 1 {
			persisted.RoundFingerprints = slices.Clone(entry.roundFingerprints)
		}
		if !entry.callStreaksReconstructible() {
			persisted.CallStreaks = maps.Clone(entry.callStreaks)
		}
		state.Tools[name] = persisted
	}
	if m.text != nil {
		text := *m.text
		state.Text = &text
	}
	return state
}

// Restore replaces the detector state with persisted state: a DoomLoopState
// (by value or pointer), decoded JSON (map[string]any), or raw JSON
// (json.RawMessage or []byte). Anything else is ignored with a warning, and
// malformed parts are dropped. StopVerdict and PendingSteer are ignored here;
// the engine restores them itself.
func (m *DoomLoopMonitor) Restore(state any) {
	var restored DoomLoopState
	valid := true
	switch s := state.(type) {
	case DoomLoopState:
		restored = s
	case *DoomLoopState:
		if valid = s != nil; valid {
			restored = *s
		}
	case map[string]any:
		restored = decodeDoomLoopState(normalizeJSONNumbers(s))
	case json.RawMessage:
		restored, valid = parseDoomLoopState(s)
	case []byte:
		restored, valid = parseDoomLoopState(s)
	default:
		valid = false
	}
	if !valid {
		log.Printf("[DoomLoop] Ignoring invalid persisted doom-loop state")
		return
	}

	tools := make(map[string]*doomLoopEntry, len(restored.Tools))
	for name, entry := range restored.Tools {
		tools[name] = restoreDoomLoopEntry(entry)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tools = tools
	m.text = nil
	if restored.Text != nil {
		m.text = &DoomLoopStreak{Fingerprint: restored.Text.Fingerprint, Streak: restored.Text.Streak}
	}
	m.escalationsUsed = max(restored.EscalationsUsed, 0)
}

func parseDoomLoopState(data []byte) (DoomLoopState, bool) {
	value, err := decodeKeyMaterialJSON(data)
	record, ok := value.(map[string]any)
	if err != nil || !ok {
		return DoomLoopState{}, false
	}
	return decodeDoomLoopState(record), true
}

// normalizeJSONNumbers re-decodes a caller-built map so its numbers and nested
// containers have the types decodeDoomLoopState expects.
func normalizeJSONNumbers(record map[string]any) map[string]any {
	encoded, err := json.Marshal(record)
	if err != nil {
		return record
	}
	value, _ := decodeKeyMaterialJSON(encoded)
	normalized, _ := value.(map[string]any)
	return normalized
}

// DoomLoopRecordOptions adjusts RecordToolCall. The zero value suits client
// tool calls checked before execution.
type DoomLoopRecordOptions struct {
	// DisallowBlock is set for post-execution records (server tools), where
	// blocking is meaningless (upstream's `allowBlock: false`).
	DisallowBlock bool
	// Detector labels the verdict. Default DoomLoopDetectorToolFingerprint.
	Detector DoomLoopDetectorKind
}

// RecordToolCall records one tool call and returns its streak plus any verdict.
//
//   - Calls to other tools do not reset a tool's streak.
//   - The same call recorded again in the same round is a duplicate and does not
//     increment the streak.
//   - A declared round's calls share the round's streak, which resets when the
//     set changes in either direction. Each exact call also carries its own
//     consecutive-round count, and the larger of the two decides.
//
// Blocked calls must be recorded too: re-issuing one is stronger evidence of a
// loop. An error means the key material is unhashable and nothing was recorded;
// the caller should retry with a fallback identity or skip detection.
func (m *DoomLoopMonitor) RecordToolCall(toolName string, keyMaterial any, round int, options DoomLoopRecordOptions) (DoomLoopCallRecord, error) {
	fingerprint, err := m.fingerprint(toolName, keyMaterial)
	if err != nil {
		return DoomLoopCallRecord{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// A declaration speaks only for the calls it contains. A call left out as
	// unhashable still records here under a fallback identity, but as a
	// non-member: it neither inherits nor moves the round's counters.
	var declared []string
	if m.declared != nil && m.declared.round == round {
		declared = m.declared.fingerprints[toolName]
	}
	declaredMember := slices.Contains(declared, fingerprint)

	previous := m.tools[toolName]
	entry := &doomLoopEntry{fingerprint: fingerprint, round: round, hasRound: true}
	if declared != nil && !declaredMember && previous != nil {
		// The persisted streak must stay paired with the call that earned it.
		entry.fingerprint = previous.fingerprint
	}
	switch {
	case previous != nil && previous.hasRound && previous.round == round:
		entry.seen = previous.seen
		entry.callStreaks = previous.callStreaks
		entry.priorSet = previous.priorSet
		entry.priorStreak = previous.priorStreak
		entry.priorCallStreaks = previous.priorCallStreaks
	case previous != nil:
		entry.priorSet = previous.roundFingerprints
		entry.priorStreak = previous.streak
		entry.priorCallStreaks = previous.callStreaks
	}
	if entry.seen == nil {
		entry.seen = map[string]struct{}{}
		entry.callStreaks = map[string]int{}
	}

	score := func(set []string) int {
		if entry.priorSet != nil && slices.Equal(entry.priorSet, set) {
			return entry.priorStreak + 1
		}
		return 1
	}
	callSet := []string{fingerprint}
	if declaredMember {
		callSet = declared
	}
	entry.roundFingerprints = callSet
	if declared != nil {
		entry.roundFingerprints = declared
	}
	entry.streak = score(entry.roundFingerprints)
	roundStreak := score(callSet)
	callStreak := entry.priorCallStreaks[fingerprint] + 1

	_, duplicate := entry.seen[fingerprint]
	entry.seen[fingerprint] = struct{}{}
	entry.callStreaks[fingerprint] = callStreak
	m.tools[toolName] = entry

	record := DoomLoopCallRecord{
		Fingerprint:      fingerprint,
		Streak:           max(roundStreak, callStreak),
		DuplicateInRound: duplicate,
	}
	action := resolveLadderAction(m.config.Ladder, record.Streak, !options.DisallowBlock, m.canEscalateLocked())
	if action == "" {
		return record, nil
	}
	record.Verdict = &DoomLoopVerdict{
		Detector:    cmp.Or(options.Detector, DoomLoopDetectorToolFingerprint),
		Action:      action,
		Streak:      record.Streak,
		Fingerprint: fingerprint,
		ToolName:    toolName,
		Message:     buildToolVerdictMessage(toolName, fingerprint, callSet, roundStreak, callStreak, declaredMember),
	}
	return record, nil
}

// ResetTextStreak clears the cross-step text streak. Call it when a late
// async-tool result is injected: the run made progress, so repeated "still
// waiting" texts must not accumulate. Tool streaks are kept.
func (m *DoomLoopMonitor) ResetTextStreak() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.text = nil
}

// RecordAssistantText records one step's assistant text and returns the
// strongest verdict of the two text detectors, or nil: text-repetition (a block
// repeating within this response) and text-streak (identical text, ignoring
// whitespace differences, across consecutive steps). Blank text neither counts
// nor resets the streak.
func (m *DoomLoopMonitor) RecordAssistantText(text string) *DoomLoopVerdict {
	if !m.config.Text.Enabled {
		return nil
	}
	normalized := strings.Join(strings.FieldsFunc(text, isJSSpace), " ")
	if normalized == "" {
		return nil
	}
	repetition := detectTextRepetition(normalized, m.config.Text)
	fingerprint := fingerprintText(normalized)

	m.mu.Lock()
	defer m.mu.Unlock()
	canEscalate := m.canEscalateLocked()

	var withinResponse *DoomLoopVerdict
	if repetition != nil {
		if action := resolveLadderAction(m.config.Ladder, repetition.Repeats, false, canEscalate); action != "" {
			withinResponse = &DoomLoopVerdict{
				Detector:    DoomLoopDetectorTextRepetition,
				Action:      action,
				Streak:      repetition.Repeats,
				Fingerprint: fingerprintText(repetition.Sample),
				Message: fmt.Sprintf("Doom loop suspected: the response repeats \"%s\" %d times in a row. "+
					"Stop repeating and take a different approach.", repetition.Sample, repetition.Repeats),
			}
		}
	}

	streak := 1
	if m.text != nil && m.text.Fingerprint == fingerprint {
		streak = m.text.Streak + 1
	}
	m.text = &DoomLoopStreak{Fingerprint: fingerprint, Streak: streak}
	action := resolveLadderAction(m.config.Ladder, streak, false, canEscalate)
	// Within-response wins ties: its message names the repeated block.
	if action == "" || (withinResponse != nil && action.strength() <= withinResponse.Action.strength()) {
		return withinResponse
	}
	return &DoomLoopVerdict{
		Detector:    DoomLoopDetectorTextStreak,
		Action:      action,
		Streak:      streak,
		Fingerprint: fingerprint,
		Message: fmt.Sprintf("Doom loop suspected: the assistant produced identical text for %d "+
			"consecutive turns. Stop repeating and take a different approach.", streak),
	}
}

// fingerprintText is FingerprintKeyMaterial for a string, which cannot fail.
func fingerprintText(text string) string {
	var canonical strings.Builder
	writeJCSString(&canonical, text)
	return sha256Hex(canonical.String())
}

// summarizeRound is a short, stable identity for a round's fingerprint set.
func summarizeRound(fingerprints []string) string {
	shown := make([]string, 0, 3)
	for _, fingerprint := range fingerprints[:min(3, len(fingerprints))] {
		shown = append(shown, fingerprint[:8])
	}
	if extra := len(fingerprints) - 3; extra > 0 {
		return fmt.Sprintf("%s+%d more…", strings.Join(shown, "+"), extra)
	}
	return strings.Join(shown, "+") + "…"
}

// buildToolVerdictMessage names what actually repeated. Steer guidance is
// deduplicated by exact text, so one piece of evidence must render one string:
// a repeating fan-out quotes the round's identity rather than each call's, and
// when the per-call count decides (or the round's membership is unknown) the
// text carries neither a fingerprint nor a count. Exact counts are in the
// verdict's Streak.
func buildToolVerdictMessage(toolName, fingerprint string, callSet []string, roundStreak, callStreak int, roundDeclared bool) string {
	if callStreak > roundStreak || !roundDeclared {
		return fmt.Sprintf("Doom loop suspected: this exact \"%s\" call has been repeated across "+
			"consecutive rounds. Repeating it will not change the result. "+
			"Take a different approach, or explain why repetition is required.", toolName)
	}
	if len(callSet) > 1 {
		return fmt.Sprintf("Doom loop suspected: tool \"%s\" was invoked in %d consecutive rounds "+
			"with the same set of %d parallel calls (round identity %s). Reissuing the same fan-out "+
			"will not change the results. Take a different approach, or explain why repetition is required.",
			toolName, roundStreak, len(callSet), summarizeRound(callSet))
	}
	return fmt.Sprintf("Doom loop suspected: tool \"%s\" was invoked in %d consecutive rounds "+
		"with identical arguments (fingerprint %s…). Repeating the call "+
		"will not change the result. Take a different approach, or explain why repetition is required.",
		toolName, roundStreak, fingerprint[:16])
}
