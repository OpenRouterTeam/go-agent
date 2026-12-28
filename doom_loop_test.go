package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

// captureDoomLoopLog redirects the standard logger for the test's duration.
func captureDoomLoopLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buf
}

func pointerTo[T any](v T) *T { return &v }

func mustCanonicalize(t *testing.T, value any) string {
	t.Helper()
	canonical, err := CanonicalizeKeyMaterial(value)
	if err != nil {
		t.Fatalf("CanonicalizeKeyMaterial(%#v): %v", value, err)
	}
	return canonical
}

func TestCanonicalizeKeyMaterial(t *testing.T) {
	type tagged struct {
		B  int    `json:"b"`
		A  string `json:"a,omitempty"`
		no int
	}
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"sorts keys recursively", map[string]any{"b": 2, "a": map[string]any{"d": 4, "c": 3}}, `{"a":{"c":3,"d":4},"b":2}`},
		{"keeps array order", []any{2, 1}, `[2,1]`},
		{"string", "query", `"query"`},
		{"integer", 42, `42`},
		{"null", nil, `null`},
		{"negative zero", math.Copysign(0, -1), `0`},
		{"1e21", 1e21, `1e+21`},
		{"just below the exponent form", 1e20, `100000000000000000000`},
		{"small decimal", 0.000001, `0.000001`},
		{"small exponent", 1.5e-7, `1.5e-7`},
		{"smallest denormal", 5e-324, `5e-324`},
		{"fraction", -123.456, `-123.456`},
		{"float32 keeps its short form", float32(0.1), `0.1`},
		{"control characters", "\b\t\n\f\r\x01\x1f\"\\/<&\u2028", "\"\\b\\t\\n\\f\\r\\u0001\\u001f\\\"\\\\/<&\u2028\""},
		{"invalid UTF-8", "a\xffb", "\"a\uFFFDb\""},
		// U+1F389 leads with 0xD83C, which sorts before U+E000 in UTF-16 but
		// after it in UTF-8.
		{"sorts keys by UTF-16 code unit", map[string]any{"\ue000": 1, "\U0001F389": 2}, "{\"\U0001F389\":2,\"\ue000\":1}"},
		{"json.Number", json.Number("10.0"), `10`},
		{"raw JSON", json.RawMessage(`{"b":1.0,"a":[]}`), `{"a":[],"b":1}`},
		{"struct", tagged{B: 1, no: 2}, `{"b":1}`},
		{"typed containers", map[string][]string{"x": {"b", "a"}}, `{"x":["b","a"]}`},
		{"functions drop from objects, null in arrays", []any{func() {}, map[string]any{"f": func() {}}}, `[null,{}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mustCanonicalize(t, tc.value); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestCanonicalizeKeyMaterialKeepsLoneSurrogates(t *testing.T) {
	// 𐀀 and a lone high surrogate share a leading code unit, so their order is
	// decided by the unit after it.
	in := `{"\ud800\udc00":1,"\ud800!":2,"s":"\ud83c\ud83c\udf89\udc00"}`
	want := "{\"s\":\"\\ud83c\U0001F389\\udc00\",\"\\ud800!\":2,\"\U00010000\":1}"
	value, err := decodeKeyMaterialJSON([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustCanonicalize(t, value); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

type panickyMarshaler struct{}

func (panickyMarshaler) MarshalJSON() ([]byte, error) { panic("marshal bug") }

func TestCanonicalizeKeyMaterialRejects(t *testing.T) {
	circularMap := map[string]any{}
	circularMap["self"] = circularMap
	circularSlice := []any{nil}
	circularSlice[0] = circularSlice
	nest := func(levels int) any {
		var deep any = "leaf"
		for range levels {
			deep = []any{deep}
		}
		return deep
	}
	cases := []struct {
		name    string
		value   any
		message string
	}{
		{"NaN", math.NaN(), "non-finite"},
		{"infinity", math.Inf(1), "non-finite"},
		{"out-of-range JSON number", json.RawMessage(`1e999`), "non-finite"},
		{"bigint", map[string]any{"id": big.NewInt(10)}, "bigint"},
		{"integer beyond float64 precision", int64(1<<53 + 1), "float64 precision"},
		{"the same inside a struct", struct{ ID uint64 }{1<<53 + 1}, "float64 precision"},
		{"circular map", circularMap, "circular"},
		{"circular slice", circularSlice, "circular"},
		{"too deep", nest(MaxCanonicalizeDepth + 1), "deeper than"},
		{"panicking marshaler", panickyMarshaler{}, "marshal bug"},
		{"invalid raw JSON", json.RawMessage(`{`), "invalid JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CanonicalizeKeyMaterial(tc.value); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("got error %v, want one containing %q", err, tc.message)
			}
		})
	}
	mustCanonicalize(t, nest(MaxCanonicalizeDepth))
	shared := map[string]any{"x": 1}
	mustCanonicalize(t, []any{shared, shared}) // repeated is not circular
}

func TestFingerprintVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/doom-loop-fingerprints.json")
	if err != nil {
		t.Fatal(err)
	}
	type vector struct {
		Name        string
		ToolName    string
		KeyMaterial json.RawMessage
		JCS         string
		Fingerprint string
	}
	var file struct{ ToolCallVectors, KeyMaterialVectors []vector }
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.ToolCallVectors) <= 5 || len(file.KeyMaterialVectors) == 0 {
		t.Fatalf("vector file is incomplete: %d tool-call, %d key-material", len(file.ToolCallVectors), len(file.KeyMaterialVectors))
	}
	check := func(v vector, fingerprint func(any) (string, error)) {
		t.Run(v.Name, func(t *testing.T) {
			material, err := decodeKeyMaterialJSON(v.KeyMaterial)
			if err != nil {
				t.Fatal(err)
			}
			if got := mustCanonicalize(t, material); got != v.JCS {
				t.Errorf("jcs: got %s, want %s", got, v.JCS)
			}
			if got, err := fingerprint(material); err != nil || got != v.Fingerprint {
				t.Errorf("fingerprint: got %s (%v), want %s", got, err, v.Fingerprint)
			}
		})
	}
	for _, v := range file.ToolCallVectors {
		check(v, func(material any) (string, error) { return FingerprintToolCall(v.ToolName, material) })
	}
	for _, v := range file.KeyMaterialVectors {
		check(v, FingerprintKeyMaterial)
	}
}

func TestFingerprintToolCallShape(t *testing.T) {
	args := map[string]any{"q": "x"}
	search, err := FingerprintToolCall("web_search", args)
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(search) {
		t.Fatalf("got %q, %v; want 64 lowercase hex characters", search, err)
	}
	if fetch, _ := FingerprintToolCall("fetch_page", args); fetch == search {
		t.Error("equal arguments on different tools share a fingerprint")
	}
	if _, err := FingerprintToolCall("t", math.NaN()); err == nil {
		t.Error("FingerprintToolCall accepted NaN")
	}
	if _, err := FingerprintKeyMaterial(math.NaN()); err == nil {
		t.Error("FingerprintKeyMaterial accepted NaN")
	}
}

func TestResolveLoopKeyMaterial(t *testing.T) {
	args := map[string]any{"command": "ls", "cwd": "/tmp", "verbose": true}
	returns := func(value any, err error) LoopKeyFunc {
		return func(map[string]any) (any, error) { return value, err }
	}
	full := func(kind LoopKeyResolutionKind) LoopKeyResolution {
		return LoopKeyResolution{Kind: kind, KeyMaterial: args, FullArguments: true}
	}
	key := func(material any) LoopKeyResolution {
		return LoopKeyResolution{Kind: LoopKeyResolved, KeyMaterial: material}
	}
	cases := []struct {
		name    string
		loopKey LoopKeyFunc
		exempt  bool
		want    LoopKeyResolution
		warning string
	}{
		{name: "absent uses the full arguments", want: full(LoopKeyResolved)},
		{name: "static exemption", exempt: true, loopKey: returns("x", nil), want: LoopKeyResolution{Kind: LoopKeyExempt}},
		{name: "fields select a subset", loopKey: LoopKeyFields("command", "cwd", "not_a_field"), want: key(map[string]any{"command": "ls", "cwd": "/tmp"})},
		{name: "empty field list falls back", loopKey: LoopKeyFields(), want: full(LoopKeyFallback), warning: "loopKey is an empty field list"},
		{name: "all fields absent falls back", loopKey: LoopKeyFields("nope", "also_nope"), want: full(LoopKeyFallback), warning: "loopKey fields [nope, also_nope] are all absent from the arguments"},
		{name: "function value", loopKey: func(a map[string]any) (any, error) { return a["command"], nil }, want: key("ls")},
		{name: "function returning its arguments", loopKey: func(a map[string]any) (any, error) { return a, nil }, want: full(LoopKeyResolved)},
		{name: "nil exempts the call", loopKey: returns(nil, nil), want: LoopKeyResolution{Kind: LoopKeyExempt}},
		{name: "typed nil exempts the call", loopKey: returns((*int)(nil), nil), want: LoopKeyResolution{Kind: LoopKeyExempt}},
		{name: "error falls back", loopKey: returns(nil, errors.New("loopKey bug")), want: full(LoopKeyFallback), warning: "loopKey threw (loopKey bug)"},
		{name: "panic falls back", loopKey: func(map[string]any) (any, error) { panic("loopKey bug") }, want: full(LoopKeyFallback), warning: "loopKey threw (panic: loopKey bug)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveLoopKeyMaterial(tc.loopKey, tc.exempt, args)
			if !strings.HasPrefix(got.Warning, tc.warning) || (tc.warning == "") != (got.Warning == "") {
				t.Errorf("warning: got %q, want prefix %q", got.Warning, tc.warning)
			}
			got.Warning = ""
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}

	t.Run("__proto__ is an ordinary field", func(t *testing.T) {
		got := ResolveLoopKeyMaterial(LoopKeyFields("__proto__"), false, map[string]any{"__proto__": "declared"})
		if want := key(map[string]any{"__proto__": "declared"}); !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})
	t.Run("nil arguments are an empty object", func(t *testing.T) {
		got := ResolveLoopKeyMaterial(nil, false, nil)
		if canonical := mustCanonicalize(t, got.KeyMaterial); canonical != "{}" {
			t.Errorf("got %s, want {}", canonical)
		}
	})
}

func repeatText(text string, n int) string {
	return strings.TrimSuffix(strings.Repeat(text+" ", n), " ")
}

func TestDetectTextRepetition(t *testing.T) {
	var filler strings.Builder
	for i := range 400_000 {
		fmt.Fprintf(&filler, "w%d ", i)
	}
	result := func(repeats, period int, sample string) *TextRepetitionResult {
		return &TextRepetitionResult{Repeats: repeats, PeriodTokens: period, CoveredTokens: repeats * period, Sample: sample}
	}
	cases := []struct {
		name    string
		text    string
		options *DoomLoopTextOptions
		want    *TextRepetitionResult
	}{
		{"single token, smallest period wins", repeatText("no", 12), nil, result(12, 1, "no")},
		{"phrase block", repeatText("I am stuck in a loop.", 6), nil, result(6, 6, "I am stuck in a loop.")},
		{"recovered output", repeatText("retry now", 6) + " but then I found the actual answer to your question about databases", nil, nil},
		{"ordinary prose", "The quick brown fox jumps over the lazy dog and then runs far away into the woods.", nil, nil},
		{"legitimate emphasis", "this is very very very good and quite long enough overall", nil, nil},
		{"documented miss: paraphrases", "I am unable to find the file. I cannot locate the file. I am not able to find that file. " +
			"The file cannot be found by me. Finding the file is not possible. I could not locate that file.", nil, nil},
		{"multi-megabyte input", filler.String() + repeatText("stuck", 20), nil, result(20, 1, "stuck")},
		{"below default thresholds", "ha ha ha", nil, nil},
		{"custom thresholds", "ha ha ha", &DoomLoopTextOptions{MinRepeats: pointerTo(3), MinCoveredTokens: pointerTo(3)}, result(3, 1, "ha")},
		{"zero period never matches", repeatText("no", 12), &DoomLoopTextOptions{MaxPeriodTokens: pointerTo(0)}, nil},
		{"zero window scans everything", repeatText("no", 500), &DoomLoopTextOptions{MaxWindowTokens: pointerTo(0)}, result(500, 1, "no")},
		{"window caps the count", repeatText("no", 500), nil, result(400, 1, "no")},
		{"JavaScript whitespace", strings.Repeat("no\ufeff", 12), nil, result(12, 1, "no")},
		{"U+0085 is not JavaScript whitespace", strings.Repeat("no\u0085", 12), nil, nil},
		// The 128-unit budget cuts the first emoji in half; the remainder must
		// not pass for the token that follows it.
		{"budget splitting an astral character", "\U0001F389" + strings.Repeat("a", 63) + " " + strings.Repeat("a", 63),
			&DoomLoopTextOptions{MaxWindowTokens: pointerTo(2), MinRepeats: pointerTo(2), MinCoveredTokens: pointerTo(2)}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectTextRepetition(tc.text, tc.options); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestResolveLadderAction(t *testing.T) {
	ladder := DoomLoopLadder{Observe: 2, Steer: DoomLoopRungDisabled, Block: 3, Stop: 6}
	full := DoomLoopLadder{Observe: 1, Steer: 2, Escalate: 3, Block: 4, Stop: 5}
	cases := []struct {
		name                      string
		ladder                    DoomLoopLadder
		streak                    int
		allowBlock, allowEscalate bool
		want                      DoomLoopAction
	}{
		{"below every rung", ladder, 1, true, true, ""},
		{"observe", ladder, 2, true, true, DoomLoopActionObserve},
		{"block", ladder, 3, true, true, DoomLoopActionBlock},
		{"past block", ladder, 5, true, true, DoomLoopActionBlock},
		{"stop", ladder, 6, true, true, DoomLoopActionStop},
		{"block falls through when disallowed", ladder, 3, false, true, DoomLoopActionObserve},
		{"stop fires when block is disallowed", ladder, 6, false, true, DoomLoopActionStop},
		{"disabled rungs", DoomLoopLadder{Observe: -1, Steer: -1, Block: -1, Stop: 4}, 3, true, true, ""},
		{"block falls through to escalate", full, 4, false, true, DoomLoopActionEscalate},
		{"escalate falls through to steer", full, 3, true, false, DoomLoopActionSteer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveLadderAction(tc.ladder, tc.streak, tc.allowBlock, tc.allowEscalate); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveDoomLoopOption(t *testing.T) {
	defaults := DefaultDoomLoopLadder()
	withLadder := func(change func(*DoomLoopLadder)) DoomLoopLadder {
		ladder := defaults
		change(&ladder)
		return ladder
	}
	cases := []struct {
		name       string
		config     DoomLoopConfig
		ladder     DoomLoopLadder
		escalation *ResolvedEscalationConfig
		warning    string // empty means nothing may be logged
	}{
		{name: "zero config is the defaults", ladder: defaults},
		{
			name:   "partial ladder merges, invalid thresholds use defaults",
			config: DoomLoopConfig{Ladder: DoomLoopLadder{Block: 5, Stop: -7}},
			ladder: withLadder(func(l *DoomLoopLadder) { l.Block = 5 }),
		},
		{
			name:    "block without stop warns",
			config:  DoomLoopConfig{Ladder: DoomLoopLadder{Stop: DoomLoopRungDisabled}},
			ladder:  withLadder(func(l *DoomLoopLadder) { l.Stop = DoomLoopRungDisabled }),
			warning: "stop disabled",
		},
		{
			name:    "dead rung warns",
			config:  DoomLoopConfig{Ladder: DoomLoopLadder{Observe: 5, Block: 2}},
			ladder:  withLadder(func(l *DoomLoopLadder) { l.Observe, l.Block = 5, 2 }),
			warning: `"observe" (5) can never fire`,
		},
		{
			name:   "an escalation without a mechanism is absent",
			config: DoomLoopConfig{Escalation: &DoomLoopEscalationConfig{Advisor: false}},
			ladder: defaults,
		},
		{
			name: "model mechanism with the default budget",
			config: DoomLoopConfig{
				Ladder:     DoomLoopLadder{Escalate: 3, Block: 4},
				Escalation: &DoomLoopEscalationConfig{Model: "openai/gpt-5"},
			},
			ladder:     withLadder(func(l *DoomLoopLadder) { l.Escalate, l.Block = 3, 4 }),
			escalation: &ResolvedEscalationConfig{Model: "openai/gpt-5", MaxEscalations: DefaultMaxEscalations},
		},
		{
			name: "invalid budget uses the default",
			config: DoomLoopConfig{
				Ladder:     DoomLoopLadder{Escalate: 2, Observe: 1},
				Escalation: &DoomLoopEscalationConfig{Advisor: true, MaxEscalations: -1},
			},
			ladder:     withLadder(func(l *DoomLoopLadder) { l.Escalate, l.Observe = 2, 1 }),
			escalation: &ResolvedEscalationConfig{Advisor: true, MaxEscalations: DefaultMaxEscalations},
		},
		{
			name: "advisor parameters enable the advisor",
			config: DoomLoopConfig{
				Ladder:     DoomLoopLadder{Escalate: 2, Observe: 1},
				Escalation: &DoomLoopEscalationConfig{AdvisorParameters: map[string]any{}, MaxEscalations: 5},
			},
			ladder:     withLadder(func(l *DoomLoopLadder) { l.Escalate, l.Observe = 2, 1 }),
			escalation: &ResolvedEscalationConfig{Advisor: true, AdvisorParameters: map[string]any{}, MaxEscalations: 5},
		},
		{
			name:    "escalate rung without a mechanism warns",
			config:  DoomLoopConfig{Ladder: DoomLoopLadder{Escalate: 3, Block: 4}},
			ladder:  withLadder(func(l *DoomLoopLadder) { l.Escalate, l.Block = 3, 4 }),
			warning: "no escalation config",
		},
		{
			// Kept, because a hook override may still request it.
			name:       "mechanism without the rung warns",
			config:     DoomLoopConfig{Escalation: &DoomLoopEscalationConfig{Model: "openai/gpt-5"}},
			ladder:     defaults,
			escalation: &ResolvedEscalationConfig{Model: "openai/gpt-5", MaxEscalations: DefaultMaxEscalations},
			warning:    "escalate ladder rung is disabled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureDoomLoopLog(t)
			for _, option := range []DoomLoopOption{tc.config, &tc.config} {
				logged.Reset()
				got := ResolveDoomLoopOption(option)
				if got == nil {
					t.Fatal("got nil")
				}
				if got.Ladder != tc.ladder {
					t.Errorf("ladder: got %+v, want %+v", got.Ladder, tc.ladder)
				}
				if !reflect.DeepEqual(got.Escalation, tc.escalation) {
					t.Errorf("escalation: got %+v, want %+v", got.Escalation, tc.escalation)
				}
				if output := logged.String(); !strings.Contains(output, tc.warning) || (tc.warning == "") != (output == "") {
					t.Errorf("log: got %q, want %q", output, tc.warning)
				}
			}
		})
	}

	t.Run("off by default", func(t *testing.T) {
		for _, option := range []DoomLoopOption{nil, DoomLoopEnabled(false), (*DoomLoopConfig)(nil)} {
			if got := ResolveDoomLoopOption(option); got != nil {
				t.Errorf("%#v: got %+v, want nil", option, got)
			}
		}
		if NewDoomLoopMonitor(nil, nil) != nil {
			t.Error("a nil config must give a nil monitor")
		}
	})
	t.Run("true is the zero config", func(t *testing.T) {
		if got, want := ResolveDoomLoopOption(DoomLoopEnabled(true)), ResolveDoomLoopOption(DoomLoopConfig{}); !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})
	t.Run("text options", func(t *testing.T) {
		want := ResolvedDoomLoopTextOptions{Enabled: true, MaxPeriodTokens: 16, MinRepeats: 4, MinCoveredTokens: 12, MaxWindowTokens: 400}
		if got := ResolveDoomLoopOption(DoomLoopEnabled(true)).Text; got != want {
			t.Errorf("defaults: got %+v, want %+v", got, want)
		}
		want.Enabled, want.MinRepeats = false, 9
		text := &DoomLoopTextOptions{Enabled: pointerTo(false), MinRepeats: pointerTo(9)}
		if got := ResolveDoomLoopOption(DoomLoopConfig{Text: text}).Text; got != want {
			t.Errorf("override: got %+v, want %+v", got, want)
		}
	})
}

func TestExtractServerToolIdentity(t *testing.T) {
	cases := []struct {
		name     string
		item     string
		toolName string
		identity string
	}{
		{"web search keeps only its action", `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"x"}}`,
			"server:web_search_call", `{"action":{"query":"x","type":"search"}}`},
		{"unknown types and __proto__ fields participate", `{"type":"future_call","id":"1","status":"completed","output":"o","result":1,"results":[],"error":null,"__proto__":"a"}`,
			"server:future_call", `{"__proto__":"a"}`},
		{"nothing identifying", `{"type":"future_call","id":"1","status":"completed"}`, "", ""},
		{"client function call", `{"type":"function_call","call_id":"c","name":"n","arguments":"{}"}`, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var item components.OutputItems
			if err := json.Unmarshal([]byte(tc.item), &item); err != nil {
				t.Fatal(err)
			}
			toolName, identity, ok := extractServerToolIdentity(item)
			if ok != (tc.toolName != "") || toolName != tc.toolName {
				t.Fatalf("got %q, %v; want %q", toolName, ok, tc.toolName)
			}
			if ok && mustCanonicalize(t, identity) != tc.identity {
				t.Errorf("got %s, want %s", mustCanonicalize(t, identity), tc.identity)
			}
		})
	}
	t.Run("unmarshalable item is skipped", func(t *testing.T) {
		logged := captureDoomLoopLog(t)
		if _, _, ok := extractServerToolIdentity(components.OutputItems{}); ok || logged.Len() == 0 {
			t.Errorf("got ok=%v, log %q; want a logged skip", ok, logged)
		}
	})
}
