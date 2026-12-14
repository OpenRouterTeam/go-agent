package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func doomLoopTestMonitor(t *testing.T, option any) *DoomLoopMonitor {
	t.Helper()
	cfg, enabled, _ := ResolveDoomLoopOption(option)
	if !enabled {
		t.Fatalf("config must resolve")
	}
	m := NewDoomLoopMonitor(cfg)
	m.SetWarningHandler(nil)
	return m
}

func doomLoopTestResume(t *testing.T, state any) *DoomLoopMonitor {
	t.Helper()
	cfg, _, _ := ResolveDoomLoopOption(true)
	m := NewDoomLoopMonitor(cfg)
	m.SetWarningHandler(nil)
	m.Restore(state)
	return m
}

func doomLoopRecord(t *testing.T, m *DoomLoopMonitor, tool string, km any, round int) DoomLoopCallRecord {
	t.Helper()
	rec, err := m.RecordToolCall(tool, km, round)
	if err != nil {
		t.Fatalf("RecordToolCall: %v", err)
	}
	return rec
}

func doomLoopActionOf(rec DoomLoopCallRecord) string {
	if rec.Verdict == nil {
		return "none"
	}
	return string(rec.Verdict.Action)
}

func doomLoopPath(p string) map[string]any { return map[string]any{"path": p} }

func doomLoopDeclarePaths(m *DoomLoopMonitor, tool string, round int, paths []string) {
	calls := make([]DoomLoopRoundCall, len(paths))
	for i, p := range paths {
		calls[i] = DoomLoopRoundCall{ToolName: tool, KeyMaterial: doomLoopPath(p)}
	}
	m.DeclareRound(round, calls)
}

// doomLoopPlayRounds plays each fan-out as one declared round of "read".
func doomLoopPlayRounds(t *testing.T, fanouts [][]string) [][]string {
	t.Helper()
	m := doomLoopTestMonitor(t, true)
	var out [][]string
	for round, paths := range fanouts {
		doomLoopDeclarePaths(m, "read", round, paths)
		var actions []string
		for _, p := range paths {
			actions = append(actions, doomLoopActionOf(doomLoopRecord(t, m, "read", doomLoopPath(p), round)))
		}
		out = append(out, actions)
	}
	return out
}

func doomLoopEq[T comparable](t *testing.T, label string, got, want []T) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", label, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", label, got, want)
		}
	}
}

func doomLoopJSONRoundTrip(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// ---------------------------------------------------------------------------
// Minimal JSON parser for the vectors: unlike encoding/json it preserves
// lone surrogate escapes (as WTF-8), which the cross-port contract needs.
// ---------------------------------------------------------------------------

type doomLoopTestParser struct {
	s   string
	pos int
}

func (p *doomLoopTestParser) ws() {
	for p.pos < len(p.s) && strings.IndexByte(" \t\r\n", p.s[p.pos]) >= 0 {
		p.pos++
	}
}

func (p *doomLoopTestParser) value() (any, error) {
	p.ws()
	if p.pos >= len(p.s) {
		return nil, errors.New("unexpected end")
	}
	switch c := p.s[p.pos]; {
	case c == '{':
		p.pos++
		obj := map[string]any{}
		p.ws()
		if p.s[p.pos] == '}' {
			p.pos++
			return obj, nil
		}
		for {
			p.ws()
			k, err := p.str()
			if err != nil {
				return nil, err
			}
			p.ws()
			if p.s[p.pos] != ':' {
				return nil, fmt.Errorf("expected ':' at %d", p.pos)
			}
			p.pos++
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			obj[k] = v
			p.ws()
			if p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.s[p.pos] == '}' {
				p.pos++
				return obj, nil
			}
			return nil, fmt.Errorf("bad object at %d", p.pos)
		}
	case c == '[':
		p.pos++
		arr := []any{}
		p.ws()
		if p.s[p.pos] == ']' {
			p.pos++
			return arr, nil
		}
		for {
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
			p.ws()
			if p.s[p.pos] == ',' {
				p.pos++
				continue
			}
			if p.s[p.pos] == ']' {
				p.pos++
				return arr, nil
			}
			return nil, fmt.Errorf("bad array at %d", p.pos)
		}
	case c == '"':
		return p.str()
	case strings.HasPrefix(p.s[p.pos:], "true"):
		p.pos += 4
		return true, nil
	case strings.HasPrefix(p.s[p.pos:], "false"):
		p.pos += 5
		return false, nil
	case strings.HasPrefix(p.s[p.pos:], "null"):
		p.pos += 4
		return nil, nil
	default:
		start := p.pos
		for p.pos < len(p.s) && strings.IndexByte("+-0123456789.eE", p.s[p.pos]) >= 0 {
			p.pos++
		}
		return strconv.ParseFloat(p.s[start:p.pos], 64)
	}
}

func doomLoopWTF8(u uint16) string {
	return string([]byte{0xE0 | byte(u>>12), 0x80 | byte(u>>6)&0x3F, 0x80 | byte(u)&0x3F})
}

func (p *doomLoopTestParser) str() (string, error) {
	if p.s[p.pos] != '"' {
		return "", fmt.Errorf("expected string at %d", p.pos)
	}
	p.pos++
	var sb strings.Builder
	for {
		c := p.s[p.pos]
		switch {
		case c == '"':
			p.pos++
			return sb.String(), nil
		case c == '\\':
			e := p.s[p.pos+1]
			p.pos += 2
			switch e {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'r':
				sb.WriteByte('\r')
			case 'b':
				sb.WriteByte('\b')
			case 'f':
				sb.WriteByte('\f')
			case 'u':
				n, err := strconv.ParseUint(p.s[p.pos:p.pos+4], 16, 16)
				if err != nil {
					return "", err
				}
				p.pos += 4
				u := uint16(n)
				if u >= 0xD800 && u <= 0xDBFF && strings.HasPrefix(p.s[p.pos:], `\u`) {
					if n2, err := strconv.ParseUint(p.s[p.pos+2:p.pos+6], 16, 16); err == nil && n2 >= 0xDC00 && n2 <= 0xDFFF {
						p.pos += 6
						sb.WriteRune(utf16.DecodeRune(rune(u), rune(n2)))
						continue
					}
				}
				if u >= 0xD800 && u <= 0xDFFF {
					sb.WriteString(doomLoopWTF8(u))
				} else {
					sb.WriteRune(rune(u))
				}
			default:
				sb.WriteByte(e)
			}
		default:
			sb.WriteByte(c)
			p.pos++
		}
	}
}

// ---------------------------------------------------------------------------
// Vectors
// ---------------------------------------------------------------------------

func TestDoomLoopFingerprintVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/doom-loop-fingerprints.json")
	if err != nil {
		t.Fatal(err)
	}
	p := &doomLoopTestParser{s: string(raw)}
	root, err := p.value()
	if err != nil {
		t.Fatal(err)
	}
	doc := root.(map[string]any)
	toolVectors := doc["toolCallVectors"].([]any)
	if len(toolVectors) == 0 {
		t.Fatal("no tool vectors")
	}
	for _, v := range toolVectors {
		vec := v.(map[string]any)
		name := vec["name"].(string)
		t.Run("tool/"+name, func(t *testing.T) {
			canonical, err := CanonicalizeKeyMaterial(vec["keyMaterial"])
			if err != nil {
				t.Fatal(err)
			}
			if canonical != vec["jcs"].(string) {
				t.Fatalf("jcs: got %q want %q", canonical, vec["jcs"])
			}
			fp, err := FingerprintToolCall(vec["toolName"].(string), vec["keyMaterial"])
			if err != nil {
				t.Fatal(err)
			}
			if fp != vec["fingerprint"].(string) {
				t.Fatalf("fingerprint: got %s want %s", fp, vec["fingerprint"])
			}
		})
	}
	for _, v := range doc["keyMaterialVectors"].([]any) {
		vec := v.(map[string]any)
		t.Run("key/"+vec["name"].(string), func(t *testing.T) {
			canonical, err := CanonicalizeKeyMaterial(vec["keyMaterial"])
			if err != nil || canonical != vec["jcs"].(string) {
				t.Fatalf("jcs: got %q (%v) want %q", canonical, err, vec["jcs"])
			}
			fp, err := FingerprintKeyMaterial(vec["keyMaterial"])
			if err != nil || fp != vec["fingerprint"].(string) {
				t.Fatalf("fingerprint: got %s (%v)", fp, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Canonicalization
// ---------------------------------------------------------------------------

func TestCanonicalizeKeyMaterial(t *testing.T) {
	type nested struct {
		B int    `json:"b"`
		A string `json:"a"`
	}
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"key order insensitive recursive", map[string]any{"b": 1, "a": map[string]any{"d": 1, "c": 2}}, `{"a":{"c":2,"d":1},"b":1}`},
		{"array order preserved", []any{"b", "a"}, `["b","a"]`},
		{"funcs dropped from objects", map[string]any{"a": 1, "f": func() {}}, `{"a":1}`},
		{"funcs null in arrays", []any{func() {}, 1}, `[null,1]`},
		{"nil is null", nil, `null`},
		{"nil kept in objects", map[string]any{"a": nil}, `{"a":null}`},
		{"true", true, `true`},
		{"string escapes", "a\"b\\c\n\t\x01\u2028", `"a\"b\\c\n\t\u0001` + "\u2028" + `"`},
		{"no html escaping", "<&>", `"<&>"`},
		{"negative zero", math.Copysign(0, -1), `0`},
		{"int", 42, `42`},
		{"uint8", uint8(7), `7`},
		{"float fraction", 1.5, `1.5`},
		{"1e21", 1e21, `1e+21`},
		{"1e20", 1e20, `100000000000000000000`},
		{"small", 1e-7, `1e-7`},
		{"0.000001", 0.000001, `0.000001`},
		{"negative", -123.456, `-123.456`},
		{"5e-324", 5e-324, `5e-324`},
		{"max", math.MaxFloat64, `1.7976931348623157e+308`},
		{"float32", float32(0.1), `0.1`},
		{"json.Number", json.Number("1.0"), `1`},
		{"raw message", json.RawMessage(`{"z":1,"a":[1,2]}`), `{"a":[1,2],"z":1}`},
		{"struct via json", nested{B: 1, A: "x"}, `{"a":"x","b":1}`},
		{"pointer followed", &nested{B: 2, A: "y"}, `{"a":"y","b":2}`},
		{"typed map", map[string]int{"b": 2, "a": 1}, `{"a":1,"b":2}`},
		{"int keys", map[int]string{10: "x", 9: "y"}, `{"10":"x","9":"y"}`},
		{"typed slice", []string{"x", "y"}, `["x","y"]`},
		{"nil slice", []any(nil), `null`},
		{"empty slice", []any{}, `[]`},
		{"nested empty", []any{[]any{}, map[string]any{}}, `[[],{}]`},
		// UTF-16 ordering: U+FF61 (one unit 0xFF61) sorts AFTER U+1F600
		// (surrogates 0xD83D...) even though its code point is smaller.
		{"utf16 key ordering", map[string]any{"\uff61": 1, "\U0001F600": 2, "a": 3}, `{"a":3,"` + "\U0001F600" + `":2,"` + "\uff61" + `":1}`},
		{"lone surrogate (WTF-8)", doomLoopWTF8(0xD800), `"\ud800"`},
		{"invalid utf8 → replacement", "a\xffb", "\"a\uFFFDb\""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CanonicalizeKeyMaterial(tc.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}

func TestCanonicalizeKeyMaterialRejects(t *testing.T) {
	cyclicMap := map[string]any{}
	cyclicMap["self"] = cyclicMap
	cyclicSlice := make([]any, 1)
	cyclicSlice[0] = cyclicSlice
	deep := any("leaf")
	for i := 0; i < MaxCanonicalizeDepth+1; i++ {
		deep = []any{deep}
	}
	type node struct{ Next *node }
	n := &node{}
	n.Next = n
	cases := []struct {
		name string
		in   any
	}{
		{"NaN", math.NaN()},
		{"Inf", map[string]any{"x": math.Inf(1)}},
		{"bigint", map[string]any{"size": big.NewInt(1)}},
		{"big value", *big.NewInt(1)},
		{"complex", complex(1, 2)},
		{"cyclic map", cyclicMap},
		{"cyclic slice", cyclicSlice},
		{"cyclic struct", n},
		{"too deep", deep},
		{"bad json.Number", json.Number("x")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CanonicalizeKeyMaterial(tc.in); err == nil {
				t.Fatalf("expected error")
			}
			if _, err := FingerprintToolCall("t", tc.in); err == nil {
				t.Fatalf("expected fingerprint error")
			}
		})
	}
	// Exactly at the cap is accepted.
	ok := any("leaf")
	for i := 0; i < MaxCanonicalizeDepth; i++ {
		ok = []any{ok}
	}
	if _, err := CanonicalizeKeyMaterial(ok); err != nil {
		t.Fatalf("depth == cap should be accepted: %v", err)
	}
	// Shared (non-cyclic) references are fine.
	shared := map[string]any{"x": 1}
	if got, err := CanonicalizeKeyMaterial([]any{shared, shared}); err != nil || got != `[{"x":1},{"x":1}]` {
		t.Fatalf("shared refs: %s %v", got, err)
	}
}

func TestFingerprintProperties(t *testing.T) {
	fp, err := FingerprintToolCall("search", map[string]any{"q": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fp) != 64 || strings.ToLower(fp) != fp {
		t.Fatalf("not lowercase sha256 hex: %s", fp)
	}
	other, _ := FingerprintToolCall("fetch", map[string]any{"q": "x"})
	if other == fp {
		t.Fatal("tool name must participate in fingerprint")
	}
	bare, _ := FingerprintKeyMaterial(map[string]any{"q": "x"})
	if bare == fp {
		t.Fatal("bare key material must differ from tool fingerprint")
	}
}

// ---------------------------------------------------------------------------
// loopKey resolution
// ---------------------------------------------------------------------------

func TestResolveLoopKeyMaterial(t *testing.T) {
	args := map[string]any{"command": "ls", "cwd": "/tmp", "verbose": true}

	if r := ResolveLoopKeyMaterial(nil, args); r.Kind != LoopKeyResolutionKey || r.Warning != "" {
		t.Fatalf("absent: %+v", r)
	}
	if r := ResolveLoopKeyMaterial(&ToolLoopKey{Exempt: true}, args); r.Kind != LoopKeyResolutionExempt {
		t.Fatalf("exempt: %+v", r)
	}
	r := ResolveLoopKeyMaterial(&ToolLoopKey{Fields: []string{"command", "cwd", "missing"}}, args)
	if r.Kind != LoopKeyResolutionKey {
		t.Fatalf("fields: %+v", r)
	}
	if c, _ := CanonicalizeKeyMaterial(r.KeyMaterial); c != `{"command":"ls","cwd":"/tmp"}` {
		t.Fatalf("fields subset: %s", c)
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Fields: []string{}}, args)
	if r.Kind != LoopKeyResolutionFallback || !strings.Contains(r.Warning, "empty field list") {
		t.Fatalf("empty fields: %+v", r)
	}
	// Empty field list must not collapse two unrelated calls.
	a := ResolveLoopKeyMaterial(&ToolLoopKey{Fields: []string{}}, map[string]any{"c": "ls"})
	b := ResolveLoopKeyMaterial(&ToolLoopKey{Fields: []string{}}, map[string]any{"c": "rm -rf /"})
	fa, _ := FingerprintToolCall("sh", a.KeyMaterial)
	fb, _ := FingerprintToolCall("sh", b.KeyMaterial)
	if fa == fb {
		t.Fatal("empty fields collapsed identities")
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Fields: []string{"nope"}}, args)
	if r.Kind != LoopKeyResolutionFallback || !strings.Contains(r.Warning, "all absent") {
		t.Fatalf("absent fields: %+v", r)
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Fields: []string{"__proto__"}}, map[string]any{"__proto__": 1})
	if c, _ := CanonicalizeKeyMaterial(r.KeyMaterial); r.Kind != LoopKeyResolutionKey || c != `{"__proto__":1}` {
		t.Fatalf("__proto__ field: %+v %s", r, c)
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Func: func(a any) (any, bool) {
		m := a.(map[string]any)
		return map[string]any{"command": m["command"]}, false
	}}, args)
	if c, _ := CanonicalizeKeyMaterial(r.KeyMaterial); r.Kind != LoopKeyResolutionKey || c != `{"command":"ls"}` {
		t.Fatalf("func value: %+v", r)
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Func: func(any) (any, bool) { return nil, true }}, args)
	if r.Kind != LoopKeyResolutionExempt {
		t.Fatalf("func exempt: %+v", r)
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Func: func(any) (any, bool) { return nil, false }}, args)
	if r.Kind != LoopKeyResolutionFallback || !strings.Contains(r.Warning, "undefined") {
		t.Fatalf("func undefined: %+v", r)
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Func: func(any) (any, bool) { panic("boom") }}, args)
	if r.Kind != LoopKeyResolutionFallback || !strings.Contains(r.Warning, "boom") {
		t.Fatalf("func panic: %+v", r)
	}
	if fmt.Sprint(r.KeyMaterial) != fmt.Sprint(args) {
		t.Fatalf("panic must fall back to full args")
	}
	// Exempt wins over Func.
	r = ResolveLoopKeyMaterial(&ToolLoopKey{Exempt: true, Func: func(any) (any, bool) { return 1, false }}, args)
	if r.Kind != LoopKeyResolutionExempt {
		t.Fatalf("precedence: %+v", r)
	}
	r = ResolveLoopKeyMaterial(&ToolLoopKey{}, args)
	if r.Kind != LoopKeyResolutionFallback {
		t.Fatalf("empty declaration: %+v", r)
	}
}

type doomLoopKeyedTool struct{ key *ToolLoopKey }

func (d doomLoopKeyedTool) LoopKey() *ToolLoopKey { return d.key }

func TestDoomLoopToolWithLoopKeyInterface(t *testing.T) {
	var tool ToolWithLoopKey = doomLoopKeyedTool{key: &ToolLoopKey{Fields: []string{"command"}}}
	m := doomLoopTestMonitor(t, true)
	// Same command, varying verbose flag: one identity.
	var last DoomLoopCallRecord
	for round, verbose := range []bool{true, false, true} {
		res := ResolveLoopKeyMaterial(tool.LoopKey(), map[string]any{"command": "ls", "verbose": verbose})
		last = doomLoopRecord(t, m, "bash", res.KeyMaterial, round)
	}
	if last.Streak != 3 || doomLoopActionOf(last) != "block" {
		t.Fatalf("loopKey subset should collapse: %+v", last)
	}
	// Different cwd under a {command,cwd} key is NOT a loop.
	m2 := doomLoopTestMonitor(t, true)
	key := &ToolLoopKey{Fields: []string{"command", "cwd"}}
	for round, cwd := range []string{"/a", "/b", "/c"} {
		res := ResolveLoopKeyMaterial(key, map[string]any{"command": "ls", "cwd": cwd})
		last = doomLoopRecord(t, m2, "bash", res.KeyMaterial, round)
	}
	if last.Verdict != nil {
		t.Fatalf("distinct cwd should not be a loop: %+v", last)
	}
}

// ---------------------------------------------------------------------------
// Text repetition
// ---------------------------------------------------------------------------

func doomLoopRepeat(s string, n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = s
	}
	return strings.Join(parts, " ")
}

func TestDetectTextRepetition(t *testing.T) {
	r := DetectTextRepetition("no no no no no no no no no no no no", DoomLoopTextOptions{})
	if r == nil || r.PeriodTokens != 1 || r.Repeats != 12 || r.Sample != "no" {
		t.Fatalf("single token: %+v", r)
	}
	phrase := "I am stuck in a loop."
	r = DetectTextRepetition(doomLoopRepeat(phrase, 6), DoomLoopTextOptions{})
	if r == nil || r.PeriodTokens != 6 || r.Repeats != 6 || r.Sample != phrase {
		t.Fatalf("phrase: %+v", r)
	}
	if r := DetectTextRepetition(doomLoopRepeat("retry now", 6)+" but then I found the actual answer to your question about databases", DoomLoopTextOptions{}); r != nil {
		t.Fatalf("recovered: %+v", r)
	}
	if r := DetectTextRepetition("The quick brown fox jumps over the lazy dog and then runs far away into the woods.", DoomLoopTextOptions{}); r != nil {
		t.Fatalf("prose: %+v", r)
	}
	if r := DetectTextRepetition("this is very very very good and quite long enough overall", DoomLoopTextOptions{}); r != nil {
		t.Fatalf("emphasis: %+v", r)
	}
	paraphrased := strings.Join([]string{
		"I am unable to find the file.", "I cannot locate the file.", "I am not able to find that file.",
		"The file cannot be found by me.", "Finding the file is not possible.", "I could not locate that file.",
	}, " ")
	if r := DetectTextRepetition(paraphrased, DoomLoopTextOptions{}); r != nil {
		t.Fatalf("paraphrase: %+v", r)
	}
	text := doomLoopRepeat("loop detected", 8)
	a, b := DetectTextRepetition(text, DoomLoopTextOptions{}), DetectTextRepetition(text, DoomLoopTextOptions{})
	if a == nil || *a != *b {
		t.Fatalf("determinism: %+v %+v", a, b)
	}
	// Tie on covered tokens prefers smallest period.
	if r := DetectTextRepetition(doomLoopRepeat("no", 12), DoomLoopTextOptions{}); r.PeriodTokens != 1 {
		t.Fatalf("tie: %+v", r)
	}
	if r := DetectTextRepetition("ha ha ha", DoomLoopTextOptions{}); r != nil {
		t.Fatalf("defaults should reject: %+v", r)
	}
	r = DetectTextRepetition("ha ha ha", DoomLoopTextOptions{MinRepeats: 3, MinCoveredTokens: 3})
	if r == nil || r.Repeats != 3 || r.PeriodTokens != 1 {
		t.Fatalf("custom: %+v", r)
	}
	// JS \s semantics: NBSP and U+FEFF are whitespace.
	r = DetectTextRepetition(doomLoopRepeat("x\u00a0y\ufeff", 6), DoomLoopTextOptions{})
	if r == nil || r.Sample != "x y" {
		t.Fatalf("js whitespace: %+v", r)
	}
}

func TestDetectTextRepetitionLargeInput(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 400_000; i++ {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString("w" + strconv.Itoa(i))
	}
	sb.WriteByte(' ')
	sb.WriteString(doomLoopRepeat("stuck", 20))
	r := DetectTextRepetition(sb.String(), DoomLoopTextOptions{})
	if r == nil || r.PeriodTokens != 1 || r.Repeats != 20 {
		t.Fatalf("large: %+v", r)
	}
}

func TestDoomLoopTailUTF16(t *testing.T) {
	if got := doomLoopTailUTF16("abcdef", 3); got != "def" {
		t.Fatalf("ascii: %q", got)
	}
	// "😀" is 2 UTF-16 units; cutting through it keeps the low surrogate.
	got := doomLoopTailUTF16("x😀yz", 3)
	if want := doomLoopWTF8(0xDE00) + "yz"; got != want {
		t.Fatalf("split pair: %q want %q", got, want)
	}
	if got := doomLoopTailUTF16("x😀yz", 4); got != "😀yz" {
		t.Fatalf("whole pair: %q", got)
	}
}

// ---------------------------------------------------------------------------
// Ladder & config
// ---------------------------------------------------------------------------

func TestResolveLadderAction(t *testing.T) {
	l := DefaultDoomLoopLadder
	cases := []struct {
		streak                    int
		allowBlock, allowEscalate bool
		want                      DoomLoopAction
	}{
		{1, true, true, ""},
		{2, true, true, DoomLoopActionObserve},
		{3, true, true, DoomLoopActionBlock},
		{5, true, true, DoomLoopActionBlock},
		{6, true, true, DoomLoopActionStop},
		{100, true, true, DoomLoopActionStop},
		{3, false, true, DoomLoopActionObserve},
		{6, false, true, DoomLoopActionStop},
	}
	for _, tc := range cases {
		if got := ResolveLadderAction(l, tc.streak, tc.allowBlock, tc.allowEscalate); got != tc.want {
			t.Fatalf("streak %d block=%v: got %q want %q", tc.streak, tc.allowBlock, got, tc.want)
		}
	}
	esc := ResolvedDoomLoopLadder{Observe: 1, Steer: 2, Escalate: 3, Block: 4, Stop: 5}
	for streak, want := range []DoomLoopAction{"", "observe", "steer", "escalate", "block", "stop"} {
		if got := ResolveLadderAction(esc, streak, true, true); got != want {
			t.Fatalf("full ladder %d: %q want %q", streak, got, want)
		}
	}
	if got := ResolveLadderAction(esc, 3, true, false); got != DoomLoopActionSteer {
		t.Fatalf("escalate disallowed: %q", got)
	}
	if got := ResolveLadderAction(esc, 4, false, true); got != DoomLoopActionEscalate {
		t.Fatalf("block disallowed falls to escalate: %q", got)
	}
	off := ResolvedDoomLoopLadder{}
	if got := ResolveLadderAction(off, 1000, true, true); got != "" {
		t.Fatalf("disabled: %q", got)
	}
}

func TestResolveDoomLoopOption(t *testing.T) {
	for _, in := range []any{nil, false, (*DoomLoopConfig)(nil)} {
		if _, enabled, _ := ResolveDoomLoopOption(in); enabled {
			t.Fatalf("%v should be disabled", in)
		}
	}
	if _, enabled, w := ResolveDoomLoopOption(42); enabled || len(w) != 1 {
		t.Fatalf("unsupported type should disable with warning")
	}
	cfg, enabled, warnings := ResolveDoomLoopOption(true)
	if !enabled || cfg.Ladder != DefaultDoomLoopLadder || !cfg.Text.Enabled || cfg.Escalation != nil || len(warnings) != 0 {
		t.Fatalf("defaults: %+v %v", cfg, warnings)
	}
	if cfg.Text != DefaultDoomLoopTextOptions {
		t.Fatalf("text defaults: %+v", cfg.Text)
	}
	cfg, _, _ = ResolveDoomLoopOption(DoomLoopConfig{Ladder: &DoomLoopLadder{Block: DoomLoopThreshold(5)}})
	if cfg.Ladder.Block != 5 || cfg.Ladder.Stop != 6 || cfg.Ladder.Observe != 2 {
		t.Fatalf("partial ladder: %+v", cfg.Ladder)
	}
	cfg, _, _ = ResolveDoomLoopOption(&DoomLoopConfig{Escalation: &DoomLoopEscalationConfig{Advisor: false}})
	if cfg.Escalation != nil {
		t.Fatal("advisor:false is not a mechanism")
	}
	cfg, _, _ = ResolveDoomLoopOption(DoomLoopConfig{Escalation: &DoomLoopEscalationConfig{Model: "m", Advisor: false}})
	if cfg.Escalation == nil || cfg.Escalation.Model != "m" || cfg.Escalation.Advisor != nil {
		t.Fatalf("advisor:false alongside model: %+v", cfg.Escalation)
	}
	cfg, _, _ = ResolveDoomLoopOption(DoomLoopConfig{Escalation: &DoomLoopEscalationConfig{Advisor: true}})
	if cfg.Escalation == nil || cfg.Escalation.Advisor != true {
		t.Fatalf("advisor:true: %+v", cfg.Escalation)
	}
	params := map[string]any{"model": "x"}
	cfg, _, _ = ResolveDoomLoopOption(DoomLoopConfig{Escalation: &DoomLoopEscalationConfig{Advisor: params}})
	if cfg.Escalation == nil || cfg.Escalation.Advisor.(map[string]any)["model"] != "x" {
		t.Fatalf("advisor object: %+v", cfg.Escalation)
	}
	f := false
	cfg, _, _ = ResolveDoomLoopOption(DoomLoopConfig{Text: &DoomLoopTextOptions{Enabled: &f}})
	if cfg.Text.Enabled {
		t.Fatal("text disabled")
	}
	cfg, _, _ = ResolveDoomLoopOption(DoomLoopConfig{Text: &DoomLoopTextOptions{MinRepeats: 7}})
	if cfg.Text.MinRepeats != 7 || cfg.Text.MaxWindowTokens != 400 || !cfg.Text.Enabled {
		t.Fatalf("text partial: %+v", cfg.Text)
	}

	hasWarning := func(ws []string, sub string) bool {
		for _, w := range ws {
			if strings.Contains(w, sub) {
				return true
			}
		}
		return false
	}
	_, _, w := ResolveDoomLoopOption(DoomLoopConfig{Ladder: &DoomLoopLadder{Block: DoomLoopThreshold(3), Stop: DoomLoopRungDisabled()}})
	if !hasWarning(w, "stop disabled") {
		t.Fatalf("block/stop hazard: %v", w)
	}
	_, _, w = ResolveDoomLoopOption(DoomLoopConfig{Ladder: &DoomLoopLadder{Observe: DoomLoopThreshold(5), Block: DoomLoopThreshold(2)}})
	if !hasWarning(w, `"observe" (5) can never fire`) {
		t.Fatalf("dead rung: %v", w)
	}

	// Escalation resolution.
	cfg, _, w = ResolveDoomLoopOption(DoomLoopConfig{
		Ladder:     &DoomLoopLadder{Escalate: DoomLoopThreshold(3)},
		Escalation: &DoomLoopEscalationConfig{Model: "openai/gpt-5"},
	})
	if cfg.Escalation == nil || *cfg.Escalation != (ResolvedEscalationConfig{Model: "openai/gpt-5", MaxEscalations: 2}) || cfg.Ladder.Escalate != 3 {
		t.Fatalf("escalation default budget: %+v %v", cfg.Escalation, w)
	}
	cfg, _, w = ResolveDoomLoopOption(DoomLoopConfig{Ladder: &DoomLoopLadder{Escalate: DoomLoopThreshold(3)}})
	if cfg.Escalation != nil || !hasWarning(w, "no escalation config") {
		t.Fatalf("rung without mechanism: %v", w)
	}
	cfg, _, w = ResolveDoomLoopOption(DoomLoopConfig{Escalation: &DoomLoopEscalationConfig{Model: "openai/gpt-5"}})
	if cfg.Escalation == nil || cfg.Ladder.Escalate != 0 || !hasWarning(w, "escalate ladder rung is disabled") {
		t.Fatalf("mechanism without rung: %+v %v", cfg, w)
	}
	cfg, _, _ = ResolveDoomLoopOption(DoomLoopConfig{
		Ladder:     &DoomLoopLadder{Escalate: DoomLoopThreshold(2)},
		Escalation: &DoomLoopEscalationConfig{Model: "openai/gpt-5", MaxEscalations: 0},
	})
	if cfg.Escalation.MaxEscalations != DefaultMaxEscalations {
		t.Fatalf("invalid budget clamps: %+v", cfg.Escalation)
	}
}

// ---------------------------------------------------------------------------
// Monitor — tool streaks
// ---------------------------------------------------------------------------

func TestDoomLoopMonitorToolStreaks(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	args := map[string]any{"query": "same thing"}
	if r := doomLoopRecord(t, m, "search", args, 1); r.Verdict != nil {
		t.Fatalf("round 1: %+v", r)
	}
	r := doomLoopRecord(t, m, "search", args, 2)
	if r.Verdict == nil || r.Verdict.Action != DoomLoopActionObserve || r.Verdict.Streak != 2 ||
		r.Verdict.Detector != DoomLoopDetectorToolFingerprint || r.Verdict.ToolName != "search" {
		t.Fatalf("round 2: %+v", r.Verdict)
	}
	r = doomLoopRecord(t, m, "search", args, 3)
	if r.Verdict.Action != DoomLoopActionBlock || r.Verdict.Streak != 3 {
		t.Fatalf("round 3: %+v", r.Verdict)
	}
	// Undeclared records use the fingerprint-free per-call text.
	if !strings.Contains(r.Verdict.Message, `this exact "search" call`) {
		t.Fatalf("undeclared single call message: %s", r.Verdict.Message)
	}
	for round := 4; round <= 6; round++ {
		r = doomLoopRecord(t, m, "search", args, round)
	}
	if r.Verdict.Action != DoomLoopActionStop || r.Streak != 6 {
		t.Fatalf("stop: %+v", r.Verdict)
	}
}

func TestDoomLoopMonitorDuplicatesInRound(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	first := doomLoopRecord(t, m, "read", doomLoopPath("a"), 0)
	second := doomLoopRecord(t, m, "read", doomLoopPath("a"), 0)
	if first.DuplicateInRound || !second.DuplicateInRound || second.Streak != first.Streak {
		t.Fatalf("dup: %+v %+v", first, second)
	}
	// Six identical fan-out calls in one round: zero detections.
	m = doomLoopTestMonitor(t, true)
	calls := make([]DoomLoopRoundCall, 6)
	for i := range calls {
		calls[i] = DoomLoopRoundCall{ToolName: "read", KeyMaterial: doomLoopPath("a")}
	}
	m.DeclareRound(0, calls)
	for i := 0; i < 6; i++ {
		if r := doomLoopRecord(t, m, "read", doomLoopPath("a"), 0); r.Verdict != nil || r.Streak != 1 {
			t.Fatalf("fan-out dup %d: %+v", i, r)
		}
	}
}

func TestDoomLoopMonitorResetsAndInterleaving(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	doomLoopRecord(t, m, "search", map[string]any{"q": "a"}, 1)
	doomLoopRecord(t, m, "search", map[string]any{"q": "a"}, 2)
	if r := doomLoopRecord(t, m, "search", map[string]any{"q": "b"}, 3); r.Streak != 1 || r.Verdict != nil {
		t.Fatalf("different args reset: %+v", r)
	}
	// Interleaved other tools do not reset.
	m = doomLoopTestMonitor(t, true)
	var r DoomLoopCallRecord
	for round := 1; round <= 3; round++ {
		r = doomLoopRecord(t, m, "search", map[string]any{"q": "x"}, round*2)
		doomLoopRecord(t, m, "read", map[string]any{"f": round}, round*2+1)
	}
	if r.Streak != 3 || doomLoopActionOf(r) != "block" {
		t.Fatalf("interleave: %+v", r)
	}
	// Key order does not defeat detection; empty calls trip.
	m = doomLoopTestMonitor(t, true)
	doomLoopRecord(t, m, "bash", map[string]any{"a": 1, "b": 2}, 1)
	if r := doomLoopRecord(t, m, "bash", map[string]any{"b": 2, "a": 1}, 2); r.Streak != 2 {
		t.Fatalf("key order: %+v", r)
	}
	m = doomLoopTestMonitor(t, true)
	for round := 1; round <= 3; round++ {
		r = doomLoopRecord(t, m, "list_tasks", map[string]any{}, round)
	}
	if doomLoopActionOf(r) != "block" {
		t.Fatalf("empty calls: %+v", r)
	}
	// Unhashable propagates an error.
	if _, err := m.RecordToolCall("x", map[string]any{"n": big.NewInt(1)}, 1); err == nil {
		t.Fatal("expected error for bigint")
	}
}

func TestDoomLoopMonitorServerTool(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	var r DoomLoopCallRecord
	var err error
	for round := 1; round <= 3; round++ {
		r, err = m.RecordServerToolCall("server:web_search", map[string]any{"q": "x"}, round)
		if err != nil {
			t.Fatal(err)
		}
	}
	if r.Verdict == nil || r.Verdict.Action != DoomLoopActionObserve || r.Verdict.Detector != DoomLoopDetectorServerToolFingerprint {
		t.Fatalf("server tool streak 3 must not block: %+v", r.Verdict)
	}
	for round := 4; round <= 6; round++ {
		r, _ = m.RecordServerToolCall("server:web_search", map[string]any{"q": "x"}, round)
	}
	if r.Verdict.Action != DoomLoopActionStop {
		t.Fatalf("server stop: %+v", r.Verdict)
	}
	// Distinct queries never build a streak.
	m = doomLoopTestMonitor(t, true)
	for round := 1; round <= 5; round++ {
		r, _ = m.RecordServerToolCall("server:web_search", map[string]any{"q": round}, round)
		if r.Verdict != nil {
			t.Fatalf("distinct: %+v", r)
		}
	}
}

func TestDoomLoopMonitorDeterministic(t *testing.T) {
	play := func() []DoomLoopCallRecord {
		m := doomLoopTestMonitor(t, true)
		var out []DoomLoopCallRecord
		seq := []string{"a", "a", "b", "a", "a", "a", "a", "a", "a"}
		for i, p := range seq {
			out = append(out, doomLoopRecord(t, m, "read", doomLoopPath(p), i))
		}
		return out
	}
	a, b := play(), play()
	for i := range a {
		ja, _ := json.Marshal(a[i])
		jb, _ := json.Marshal(b[i])
		if string(ja) != string(jb) {
			t.Fatalf("mismatch at %d: %s vs %s", i, ja, jb)
		}
	}
}

// ---------------------------------------------------------------------------
// Monitor — fan-out
// ---------------------------------------------------------------------------

func TestDoomLoopFanOutRounds(t *testing.T) {
	cases := []struct {
		name    string
		fanouts [][]string
		want    [][]string
	}{
		{
			"repeating distinct fan-out accumulates",
			[][]string{{"a", "b", "c"}, {"a", "b", "c"}, {"a", "b", "c"}},
			[][]string{{"none", "none", "none"}, {"observe", "observe", "observe"}, {"block", "block", "block"}},
		},
		{
			"order-insensitive within round",
			[][]string{{"a", "b", "c"}, {"c", "a", "b"}, {"b", "c", "a"}},
			[][]string{{"none", "none", "none"}, {"observe", "observe", "observe"}, {"block", "block", "block"}},
		},
		{
			"membership change scored per call",
			[][]string{{"a", "b"}, {"a", "b"}, {"a", "z"}, {"a", "z"}},
			[][]string{{"none", "none"}, {"observe", "observe"}, {"block", "none"}, {"block", "observe"}},
		},
		{
			"subset flags repeated calls",
			[][]string{{"a", "b", "c"}, {"a", "b"}},
			[][]string{{"none", "none", "none"}, {"observe", "observe"}},
		},
		{
			"superset never flags the new member",
			[][]string{{"a", "b"}, {"a", "b"}, {"a", "b", "c"}},
			[][]string{{"none", "none"}, {"observe", "observe"}, {"block", "block", "none"}},
		},
		{
			"superset permuted",
			[][]string{{"a", "b"}, {"a", "b"}, {"c", "a", "b"}},
			[][]string{{"none", "none"}, {"observe", "observe"}, {"none", "block", "block"}},
		},
		{
			"expanding fan-out",
			[][]string{{"a"}, {"a", "b"}, {"a", "b", "c"}, {"a", "b", "c", "d"}},
			[][]string{{"none"}, {"observe", "none"}, {"block", "observe", "none"}, {"block", "block", "observe", "none"}},
		},
		{
			"single-call rounds",
			[][]string{{"a"}, {"a"}, {"a"}, {"a"}},
			[][]string{{"none"}, {"observe"}, {"block"}, {"block"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := doomLoopPlayRounds(t, tc.fanouts)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v", got)
			}
			for i := range got {
				doomLoopEq(t, fmt.Sprintf("round %d", i), got[i], tc.want[i])
			}
		})
	}
}

func TestDoomLoopUndeclaredRounds(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	doomLoopRecord(t, m, "server:web_search", map[string]any{"q": "x"}, 0)
	repeated := doomLoopRecord(t, m, "server:web_search", map[string]any{"q": "x"}, 1)
	fresh := doomLoopRecord(t, m, "server:web_search", map[string]any{"q": "y"}, 1)
	if repeated.Streak != 2 || fresh.Streak != 1 || fresh.Verdict != nil {
		t.Fatalf("undeclared: %+v %+v", repeated, fresh)
	}

	undeclared := func(rounds [][]string) [][]string {
		m := doomLoopTestMonitor(t, true)
		var out [][]string
		for round, paths := range rounds {
			var scored []string
			for _, p := range paths {
				r := doomLoopRecord(t, m, "read", doomLoopPath(p), round)
				scored = append(scored, fmt.Sprintf("%d:%s", r.Streak, doomLoopActionOf(r)))
			}
			out = append(out, scored)
		}
		return out
	}
	cases := []struct {
		rounds, want [][]string
	}{
		{[][]string{{"a", "b"}, {"a", "b"}}, [][]string{{"1:none", "1:none"}, {"2:observe", "2:observe"}}},
		{[][]string{{"a", "b"}, {"b", "a"}}, [][]string{{"1:none", "1:none"}, {"2:observe", "2:observe"}}},
		{[][]string{{"b", "a"}, {"b", "c"}, {"b", "d"}}, [][]string{{"1:none", "1:none"}, {"2:observe", "1:none"}, {"3:block", "1:none"}}},
	}
	for i, tc := range cases {
		got := undeclared(tc.rounds)
		for r := range got {
			doomLoopEq(t, fmt.Sprintf("case %d round %d", i, r), got[r], tc.want[r])
		}
	}

	// One verdict text per undeclared multi-call round.
	m = doomLoopTestMonitor(t, true)
	for round := 1; round <= 4; round++ {
		texts := map[string]bool{}
		for _, cmd := range []string{"a", "b"} {
			r, _ := m.RecordToolCallWithOptions("sh", map[string]any{"cmd": cmd}, round, DoomLoopRecordOptions{DisallowBlock: true})
			if r.Verdict != nil {
				texts[r.Verdict.Message] = true
			}
		}
		if len(texts) > 1 {
			t.Fatalf("round %d produced %d texts", round, len(texts))
		}
	}
}

func TestDoomLoopNonMembers(t *testing.T) {
	unhashable := map[string]any{"size": big.NewInt(1)}
	declare := func(m *DoomLoopMonitor, round int) {
		m.DeclareRound(round, []DoomLoopRoundCall{
			{ToolName: "read", KeyMaterial: doomLoopPath("a")},
			{ToolName: "read", KeyMaterial: unhashable},
		})
	}
	fallback := map[string]any{"size": "fallback-identity"}

	t.Run("non-member does not inherit round streak", func(t *testing.T) {
		m := doomLoopTestMonitor(t, true)
		for round := 0; round < 2; round++ {
			declare(m, round)
			doomLoopRecord(t, m, "read", doomLoopPath("a"), round)
		}
		declare(m, 2)
		member := doomLoopRecord(t, m, "read", doomLoopPath("a"), 2)
		dropped := doomLoopRecord(t, m, "read", fallback, 2)
		if member.Streak != 3 || dropped.Streak != 1 || dropped.Verdict != nil {
			t.Fatalf("member %+v dropped %+v", member, dropped)
		}
	})

	t.Run("unhashable reissued accumulates per call", func(t *testing.T) {
		m := doomLoopTestMonitor(t, true)
		var members, drops []int
		for round := 0; round < 3; round++ {
			declare(m, round)
			members = append(members, doomLoopRecord(t, m, "read", doomLoopPath("a"), round).Streak)
			drops = append(drops, doomLoopRecord(t, m, "read", fallback, round).Streak)
		}
		doomLoopEq(t, "members", members, []int{1, 2, 3})
		doomLoopEq(t, "dropped", drops, []int{1, 2, 3})
	})

	for _, droppedFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("rides along droppedFirst=%v", droppedFirst), func(t *testing.T) {
			m := doomLoopTestMonitor(t, true)
			var streaks []int
			for round := 0; round < 4; round++ {
				declare(m, round)
				if droppedFirst {
					doomLoopRecord(t, m, "read", fallback, round)
				}
				streaks = append(streaks, doomLoopRecord(t, m, "read", doomLoopPath("a"), round).Streak)
				if !droppedFirst {
					doomLoopRecord(t, m, "read", fallback, round)
				}
			}
			doomLoopEq(t, "streaks", streaks, []int{1, 2, 3, 4})
		})
	}

	t.Run("persists against the member that earned it", func(t *testing.T) {
		m := doomLoopTestMonitor(t, true)
		for round := 0; round < 2; round++ {
			declare(m, round)
			doomLoopRecord(t, m, "read", doomLoopPath("a"), round)
			doomLoopRecord(t, m, "read", fallback, round)
		}
		state := m.GetState()
		if r := doomLoopRecord(t, doomLoopTestResume(t, state), "read", fallback, 0); r.Streak != 3 {
			t.Fatalf("non-member own repeat: %+v", r)
		}
		if r := doomLoopRecord(t, doomLoopTestResume(t, state), "read", map[string]any{"size": "never"}, 0); r.Streak != 1 || r.Verdict != nil {
			t.Fatalf("fresh: %+v", r)
		}
		resumed := doomLoopTestResume(t, state)
		doomLoopDeclarePaths(resumed, "read", 0, []string{"a"})
		if r := doomLoopRecord(t, resumed, "read", doomLoopPath("a"), 0); r.Streak != 3 {
			t.Fatalf("member: %+v", r)
		}
	})

	t.Run("phantom declared member disappears", func(t *testing.T) {
		m := doomLoopTestMonitor(t, true)
		var streaks []int
		for round := 0; round < 4; round++ {
			paths := []string{"a"}
			if round < 2 {
				paths = append(paths, "phantom")
			}
			doomLoopDeclarePaths(m, "read", round, paths)
			streaks = append(streaks, doomLoopRecord(t, m, "read", doomLoopPath("a"), round).Streak)
		}
		doomLoopEq(t, "streaks", streaks, []int{1, 2, 3, 4})
	})

	t.Run("HITL member drops from resumed round", func(t *testing.T) {
		m := doomLoopTestMonitor(t, true)
		var got []string
		for round := 0; round < 3; round++ {
			members := []string{"work"}
			if round == 0 {
				members = append(members, "gated")
			}
			doomLoopDeclarePaths(m, "deploy", round, members)
			for _, p := range members {
				r := doomLoopRecord(t, m, "deploy", doomLoopPath(p), round)
				if p == "work" {
					got = append(got, fmt.Sprintf("%d:%s", r.Streak, doomLoopActionOf(r)))
				}
			}
		}
		doomLoopEq(t, "work", got, []string{"1:none", "2:observe", "3:block"})
	})
}

func TestDoomLoopVerdictMessages(t *testing.T) {
	steer := DoomLoopConfig{Ladder: &DoomLoopLadder{Steer: DoomLoopThreshold(2)}}
	play := func(rounds [][]string, collectRound int) ([]string, []int) {
		m := doomLoopTestMonitor(t, steer)
		var msgs []string
		var streaks []int
		for round, paths := range rounds {
			doomLoopDeclarePaths(m, "read", round, paths)
			for _, p := range paths {
				r := doomLoopRecord(t, m, "read", doomLoopPath(p), round)
				if round == collectRound && r.Verdict != nil {
					msgs = append(msgs, r.Verdict.Message)
					streaks = append(streaks, r.Verdict.Streak)
				}
			}
		}
		return msgs, streaks
	}
	distinct := func(ss []string) int {
		set := map[string]bool{}
		for _, s := range ss {
			set[s] = true
		}
		return len(set)
	}

	msgs, _ := play([][]string{{"a", "b", "c"}, {"a", "b", "c"}}, 1)
	if len(msgs) != 3 || distinct(msgs) != 1 || !strings.Contains(msgs[0], "3 parallel calls") {
		t.Fatalf("repeating round: %v", msgs)
	}
	if !strings.Contains(msgs[0], "round identity ") {
		t.Fatalf("round identity summary: %s", msgs[0])
	}

	msgs, streaks := play([][]string{{"a"}, {"a", "b"}, {"a", "b", "c"}, {"a", "b", "c", "d"}}, 3)
	doomLoopEq(t, "staggered streaks", streaks, []int{4, 3, 2})
	if len(msgs) != 3 || distinct(msgs) != 1 {
		t.Fatalf("staggered: %v", msgs)
	}

	msgs, _ = play([][]string{{"a"}, {"a", "b"}, {"a", "b"}}, 2)
	if len(msgs) != 2 || distinct(msgs) != 2 ||
		!strings.Contains(msgs[0], `this exact "read" call has been repeated`) ||
		!strings.Contains(msgs[1], "same set of 2 parallel calls") {
		t.Fatalf("mixed: %v", msgs)
	}

	wide := make([]string, 20)
	for i := range wide {
		wide[i] = "f" + strconv.Itoa(i)
	}
	msgs, _ = play([][]string{wide, wide, append(append([]string{}, wide...), "new")}, 2)
	if len(msgs) != 20 || distinct(msgs) != 1 {
		t.Fatalf("wide: %d msgs %d distinct", len(msgs), distinct(msgs))
	}

	// >3 members summary.
	if s := doomLoopSummarizeRound([]string{"aaaaaaaaaa", "bbbbbbbbbb", "cccccccccc", "dddddddddd", "eeeeeeeeee"}); s != "aaaaaaaa+bbbbbbbb+cccccccc+2 more…" {
		t.Fatalf("summary: %s", s)
	}

	m := doomLoopTestMonitor(t, true)
	var last string
	for round := 1; round <= 3; round++ {
		doomLoopDeclarePaths(m, "read", round, []string{"same"})
		if r := doomLoopRecord(t, m, "read", doomLoopPath("same"), round); r.Verdict != nil {
			last = r.Verdict.Message
		}
	}
	if !strings.Contains(last, "identical arguments (fingerprint") {
		t.Fatalf("single call text: %s", last)
	}
}

// ---------------------------------------------------------------------------
// Escalation budget
// ---------------------------------------------------------------------------

func doomLoopEscalateConfig(maxEscalations int) DoomLoopConfig {
	return DoomLoopConfig{
		Ladder: &DoomLoopLadder{
			Observe:  DoomLoopThreshold(1),
			Steer:    DoomLoopRungDisabled(),
			Escalate: DoomLoopThreshold(2),
			Block:    DoomLoopThreshold(5),
			Stop:     DoomLoopThreshold(8),
		},
		Escalation: &DoomLoopEscalationConfig{Model: "openai/gpt-5", MaxEscalations: maxEscalations},
	}
}

func TestDoomLoopEscalationBudget(t *testing.T) {
	args := map[string]any{"q": "same"}
	m := doomLoopTestMonitor(t, doomLoopEscalateConfig(2))
	want := []string{"observe", "escalate", "escalate"}
	for i, w := range want {
		r := doomLoopRecord(t, m, "search", args, i+1)
		if doomLoopActionOf(r) != w || r.Streak != i+1 {
			t.Fatalf("round %d: %+v", i+1, r)
		}
	}

	m = doomLoopTestMonitor(t, doomLoopEscalateConfig(1))
	doomLoopRecord(t, m, "search", args, 1)
	if r := doomLoopRecord(t, m, "search", args, 2); doomLoopActionOf(r) != "escalate" {
		t.Fatalf("escalate: %+v", r)
	}
	m.ConsumeEscalation()
	if m.CanEscalate() || m.EscalationsUsed() != 1 {
		t.Fatal("budget should be exhausted")
	}
	if r := doomLoopRecord(t, m, "search", args, 3); doomLoopActionOf(r) != "observe" || r.Streak != 3 {
		t.Fatalf("falls through: %+v", r)
	}
	doomLoopRecord(t, m, "search", args, 4)
	if r := doomLoopRecord(t, m, "search", args, 5); doomLoopActionOf(r) != "block" {
		t.Fatalf("block unaffected: %+v", r)
	}

	// Round-trip.
	m = doomLoopTestMonitor(t, doomLoopEscalateConfig(2))
	m.ConsumeEscalation()
	blob := doomLoopJSONRoundTrip(t, m.GetState()).(map[string]any)
	if blob["escalationsUsed"] != float64(1) {
		t.Fatalf("blob: %v", blob)
	}
	cfg, _, _ := ResolveDoomLoopOption(doomLoopEscalateConfig(2))
	resumed := NewDoomLoopMonitorWithState(cfg, blob)
	resumed.SetWarningHandler(nil)
	if !resumed.CanEscalate() {
		t.Fatal("should be able to escalate once more")
	}
	resumed.ConsumeEscalation()
	if resumed.CanEscalate() {
		t.Fatal("budget should be exhausted after resume")
	}

	// No mechanism: never escalates.
	m = doomLoopTestMonitor(t, true)
	if m.CanEscalate() {
		t.Fatal("no escalation config")
	}

	// Text verdicts can escalate too.
	m = doomLoopTestMonitor(t, doomLoopEscalateConfig(2))
	m.RecordAssistantText("same words")
	if v := m.RecordAssistantText("same words"); v == nil || v.Action != DoomLoopActionEscalate || v.Detector != DoomLoopDetectorTextStreak {
		t.Fatalf("text escalate: %+v", v)
	}
}

// ---------------------------------------------------------------------------
// Monitor — text
// ---------------------------------------------------------------------------

func TestDoomLoopMonitorText(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	v := m.RecordAssistantText(doomLoopRepeat("I am stuck.", 20))
	if v == nil || v.Detector != DoomLoopDetectorTextRepetition || v.Action != DoomLoopActionStop || v.Streak != 20 {
		t.Fatalf("within response: %+v", v)
	}
	wantFP, _ := FingerprintKeyMaterial("I am stuck.")
	if v.Fingerprint != wantFP {
		t.Fatalf("repetition fingerprint: %s", v.Fingerprint)
	}

	m = doomLoopTestMonitor(t, true)
	const s = "Let me try that again."
	if v := m.RecordAssistantText(s); v != nil {
		t.Fatalf("first: %+v", v)
	}
	if v := m.RecordAssistantText(s); v == nil || v.Detector != DoomLoopDetectorTextStreak || v.Action != DoomLoopActionObserve || v.Streak != 2 {
		t.Fatalf("second: %+v", v)
	}
	if v := m.RecordAssistantText(s); v.Action != DoomLoopActionObserve || v.Streak != 3 {
		t.Fatalf("text cannot block: %+v", v)
	}
	m.RecordAssistantText(s)
	m.RecordAssistantText(s)
	if v := m.RecordAssistantText(s); v.Action != DoomLoopActionStop || v.Streak != 6 {
		t.Fatalf("stop: %+v", v)
	}

	m = doomLoopTestMonitor(t, true)
	m.RecordAssistantText("Retrying   the\nsame plan.")
	v = m.RecordAssistantText("Retrying the same plan.")
	if v == nil || v.Streak != 2 {
		t.Fatalf("whitespace normalized: %+v", v)
	}
	if fp, _ := FingerprintKeyMaterial("Retrying the same plan."); v.Fingerprint != fp {
		t.Fatalf("cross-step fingerprint is of normalized text")
	}

	m = doomLoopTestMonitor(t, true)
	for _, p := range []string{"I am unable to find the file.", "I cannot locate the file.", "I am not able to find that file.",
		"The file cannot be found.", "Locating the file is not possible.", "I could not find that file."} {
		if v := m.RecordAssistantText(p); v != nil {
			t.Fatalf("paraphrase: %+v", v)
		}
	}

	m = doomLoopTestMonitor(t, true)
	m.RecordAssistantText("same")
	m.RecordAssistantText("")
	m.RecordAssistantText("   ")
	if v := m.RecordAssistantText("same"); v == nil || v.Streak != 2 {
		t.Fatalf("empty no-op: %+v", v)
	}
	m.ResetTextStreak()
	if v := m.RecordAssistantText("same"); v != nil {
		t.Fatalf("reset: %+v", v)
	}

	f := false
	m = doomLoopTestMonitor(t, DoomLoopConfig{Text: &DoomLoopTextOptions{Enabled: &f}})
	if v := m.RecordAssistantText(doomLoopRepeat("loop", 30)); v != nil {
		t.Fatalf("disabled: %+v", v)
	}
}

// ---------------------------------------------------------------------------
// State round-trip
// ---------------------------------------------------------------------------

func TestDoomLoopStateRoundTrip(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	doomLoopRecord(t, m, "search", map[string]any{"q": "x"}, 1)
	doomLoopRecord(t, m, "search", map[string]any{"q": "x"}, 2)
	m.RecordAssistantText("hello")
	blob := doomLoopJSONRoundTrip(t, m.GetState())
	resumed := doomLoopTestResume(t, blob)
	r := doomLoopRecord(t, resumed, "search", map[string]any{"q": "x"}, 1)
	if r.Streak != 3 || doomLoopActionOf(r) != "block" {
		t.Fatalf("resume: %+v", r)
	}
	if v := resumed.RecordAssistantText("hello"); v == nil || v.Streak != 2 {
		t.Fatalf("text resume: %+v", v)
	}

	// Typed state, pointer state, raw bytes all accepted.
	st := m.GetState()
	raw, _ := json.Marshal(st)
	for _, in := range []any{st, &st, raw, json.RawMessage(raw)} {
		r := doomLoopRecord(t, doomLoopTestResume(t, in), "search", map[string]any{"q": "x"}, 9)
		if r.Streak != 3 {
			t.Fatalf("%T: %+v", in, r)
		}
	}

	// Single-call resume increments regardless of round numbering.
	m = doomLoopTestMonitor(t, true)
	doomLoopRecord(t, m, "read", doomLoopPath("a"), 0)
	doomLoopRecord(t, m, "read", doomLoopPath("a"), 1)
	if r := doomLoopRecord(t, doomLoopTestResume(t, m.GetState()), "read", doomLoopPath("a"), 0); r.Streak != 3 {
		t.Fatalf("single resume: %+v", r)
	}

	// Snapshot isolation.
	m = doomLoopTestMonitor(t, true)
	doomLoopRecord(t, m, "a", map[string]any{}, 1)
	snap := m.GetState()
	doomLoopRecord(t, m, "a", map[string]any{}, 2)
	if snap.Tools["a"].Streak != 1 || m.GetState().Tools["a"].Streak != 2 {
		t.Fatal("snapshot must not alias live state")
	}

	// Empty monitor serializes tools as {}.
	b, _ := json.Marshal(doomLoopTestMonitor(t, true).GetState())
	if string(b) != `{"tools":{}}` {
		t.Fatalf("empty state: %s", b)
	}
}

func TestDoomLoopStateFanOutRoundTrip(t *testing.T) {
	m := doomLoopTestMonitor(t, true)
	for round := 0; round < 2; round++ {
		doomLoopDeclarePaths(m, "read", round, []string{"a", "b"})
		doomLoopRecord(t, m, "read", doomLoopPath("a"), round)
		doomLoopRecord(t, m, "read", doomLoopPath("b"), round)
	}
	wire := doomLoopJSONRoundTrip(t, m.GetState())
	resumed := doomLoopTestResume(t, wire)
	doomLoopDeclarePaths(resumed, "read", 0, []string{"a", "b"})
	r := doomLoopRecord(t, resumed, "read", doomLoopPath("a"), 0)
	if r.Streak != 3 || doomLoopActionOf(r) != "block" {
		t.Fatalf("fan-out resume: %+v", r)
	}

	// Steady state omits callStreaks; every member resumes alone at 3.
	m = doomLoopTestMonitor(t, true)
	paths := []string{"a", "b", "c"}
	for round := 0; round < 2; round++ {
		doomLoopDeclarePaths(m, "read", round, paths)
		for _, p := range paths {
			doomLoopRecord(t, m, "read", doomLoopPath(p), round)
		}
	}
	saved := m.GetState()
	if s := saved.Tools["read"]; s.Streak != 2 || len(s.RoundFingerprints) != 3 || s.CallStreaks != nil {
		t.Fatalf("saved: %+v", s)
	}
	for _, p := range paths {
		resumed := doomLoopTestResume(t, saved)
		doomLoopDeclarePaths(resumed, "read", 0, []string{p})
		if r := doomLoopRecord(t, resumed, "read", doomLoopPath(p), 0); r.Streak != 3 || doomLoopActionOf(r) != "block" {
			t.Fatalf("solo %s: %+v", p, r)
		}
	}
	resumed = doomLoopTestResume(t, saved)
	doomLoopDeclarePaths(resumed, "read", 0, []string{"never-before"})
	if r := doomLoopRecord(t, resumed, "read", doomLoopPath("never-before"), 0); r.Streak != 1 || r.Verdict != nil {
		t.Fatalf("fresh: %+v", r)
	}

	// Shrunk round persists per-call evidence.
	m = doomLoopTestMonitor(t, true)
	doomLoopDeclarePaths(m, "deploy", 0, []string{"work", "gated"})
	doomLoopRecord(t, m, "deploy", doomLoopPath("work"), 0)
	doomLoopRecord(t, m, "deploy", doomLoopPath("gated"), 0)
	doomLoopDeclarePaths(m, "deploy", 1, []string{"work"})
	if r := doomLoopRecord(t, m, "deploy", doomLoopPath("work"), 1); r.Streak != 2 {
		t.Fatalf("before save: %+v", r)
	}
	st := m.GetState()
	if st.Tools["deploy"].CallStreaks == nil {
		t.Fatalf("shrunk round must persist callStreaks: %+v", st.Tools["deploy"])
	}
	resumed = doomLoopTestResume(t, doomLoopJSONRoundTrip(t, st))
	doomLoopDeclarePaths(resumed, "deploy", 0, []string{"work"})
	if r := doomLoopRecord(t, resumed, "deploy", doomLoopPath("work"), 0); r.Streak != 3 || doomLoopActionOf(r) != "block" {
		t.Fatalf("after resume: %+v", r)
	}
}

func TestDoomLoopRestoreLegacyAndCorrupt(t *testing.T) {
	fpA, _ := FingerprintToolCall("read", doomLoopPath("a"))

	// Legacy blob: no roundFingerprints / callStreaks.
	legacy := fmt.Sprintf(`{"tools":{"read":{"fingerprint":%q,"streak":2}}}`, fpA)
	if r := doomLoopRecord(t, doomLoopTestResume(t, []byte(legacy)), "read", doomLoopPath("a"), 0); r.Streak != 3 {
		t.Fatalf("legacy: %+v", r)
	}
	if r := doomLoopRecord(t, doomLoopTestResume(t, []byte(legacy)), "read", doomLoopPath("b"), 0); r.Streak != 1 {
		t.Fatalf("legacy other call: %+v", r)
	}

	var warnings []string
	var mu sync.Mutex
	cfg, _, _ := ResolveDoomLoopOption(true)
	m := NewDoomLoopMonitor(cfg)
	m.SetWarningHandler(func(s string) { mu.Lock(); warnings = append(warnings, s); mu.Unlock() })
	m.Restore("not an object")
	if len(warnings) == 0 {
		t.Fatal("expected warning")
	}
	if r := doomLoopRecord(t, m, "search", map[string]any{"q": "x"}, 1); r.Verdict != nil {
		t.Fatalf("fresh after corrupt: %+v", r)
	}
	for _, bad := range []any{[]any{1, 2}, 42, nil, []byte("{"), (*DoomLoopSerializedState)(nil)} {
		before := len(warnings)
		m.Restore(bad)
		if len(warnings) == before {
			t.Fatalf("expected warning for %#v", bad)
		}
	}

	// Malformed entries are dropped individually; streak clamped.
	mixed := fmt.Sprintf(`{
		"tools": {
			"good": {"fingerprint": %q, "streak": 2},
			"badfp": {"fingerprint": 5, "streak": 2},
			"nullstreak": {"fingerprint": "x", "streak": null},
			"neg": {"fingerprint": %q, "streak": -50},
			"huge": {"fingerprint": "y", "streak": 1e12},
			"badset": {"fingerprint": %q, "streak": 2, "roundFingerprints": [1, 2]},
			"badcounts": {"fingerprint": %q, "streak": 2, "callStreaks": {"a": "x", "b": -1}},
			"notobj": 7
		},
		"text": {"fingerprint": 1, "streak": 1},
		"escalationsUsed": -3
	}`, fpA, fpA, fpA, fpA)
	m = doomLoopTestResume(t, []byte(mixed))
	st := m.GetState()
	if _, ok := st.Tools["badfp"]; ok {
		t.Fatal("badfp should be dropped")
	}
	if _, ok := st.Tools["nullstreak"]; ok {
		t.Fatal("null streak should be dropped")
	}
	if _, ok := st.Tools["notobj"]; ok {
		t.Fatal("non-object should be dropped")
	}
	if st.Tools["neg"].Streak != 1 || st.Tools["huge"].Streak != 1_000_000 {
		t.Fatalf("clamping: %+v %+v", st.Tools["neg"], st.Tools["huge"])
	}
	if st.Text != nil || st.EscalationsUsed != 0 {
		t.Fatalf("text/escalations: %+v", st)
	}
	if st.Tools["badset"].RoundFingerprints != nil {
		t.Fatalf("bad set falls back: %+v", st.Tools["badset"])
	}
	if r := doomLoopRecord(t, m, "good", doomLoopPath("a"), 0); r.Streak != 1 {
		// "good" tool fingerprint was computed for "read", so a "good" call differs.
		t.Fatalf("good: %+v", r)
	}

	// __proto__ is ordinary data.
	m = doomLoopTestResume(t, []byte(`{"tools":{"__proto__":{"fingerprint":"x","streak":999}}}`))
	if r := doomLoopRecord(t, m, "unrelated_tool", map[string]any{"q": "first"}, 1); r.Streak != 1 || r.Verdict != nil {
		t.Fatalf("__proto__ leak: %+v", r)
	}
	m = doomLoopTestMonitor(t, true)
	doomLoopRecord(t, m, "__proto__", map[string]any{}, 1)
	if r := doomLoopRecord(t, m, "__proto__", map[string]any{}, 2); r.Streak != 2 {
		t.Fatalf("__proto__ tool: %+v", r)
	}
	revived := doomLoopJSONRoundTrip(t, m.GetState()).(map[string]any)
	if _, ok := revived["tools"].(map[string]any)["__proto__"]; !ok {
		t.Fatal("__proto__ tool must round-trip")
	}

	// Engine-owned fields survive JSON as part of the struct but are ignored by Restore.
	st = DoomLoopSerializedState{
		Tools:        map[string]DoomLoopStreak{},
		StopVerdict:  &DoomLoopVerdict{Detector: DoomLoopDetectorTextStreak, Action: DoomLoopActionStop, Streak: 6, Fingerprint: "f", Message: "m"},
		PendingSteer: []string{"x"},
	}
	b, _ := json.Marshal(st)
	if !strings.Contains(string(b), `"stopVerdict":{"detector":"text-streak","action":"stop","streak":6,"fingerprint":"f","message":"m"}`) ||
		!strings.Contains(string(b), `"pendingSteer":["x"]`) {
		t.Fatalf("json tags: %s", b)
	}
	m = doomLoopTestResume(t, st)
	if got := m.GetState(); got.StopVerdict != nil || got.PendingSteer != nil {
		t.Fatal("engine-owned fields are not monitor state")
	}
}

// ---------------------------------------------------------------------------
// Concurrency
// ---------------------------------------------------------------------------

func TestDoomLoopMonitorConcurrent(t *testing.T) {
	m := doomLoopTestMonitor(t, doomLoopEscalateConfig(100))
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for round := 0; round < 50; round++ {
				tool := "t" + strconv.Itoa(g%3)
				m.DeclareRound(round, []DoomLoopRoundCall{{ToolName: tool, KeyMaterial: map[string]any{"g": g}}})
				_, _ = m.RecordToolCall(tool, map[string]any{"g": g}, round)
				_, _ = m.RecordServerToolCall("server", map[string]any{"x": 1}, round)
				m.RecordAssistantText("same text")
				_ = m.GetState()
				_ = m.CanEscalate()
				if round%10 == 0 {
					m.ConsumeEscalation()
				}
			}
		}(g)
	}
	wg.Wait()
	if m.EscalationsUsed() != 40 {
		t.Fatalf("escalations: %d", m.EscalationsUsed())
	}
}

func TestDoomLoopHookTypesJSON(t *testing.T) {
	p := DoomLoopDetectedPayload{
		Detector: DoomLoopDetectorToolFingerprint, Action: DoomLoopActionBlock, Streak: 3,
		Fingerprint: "f", ToolName: "read", ToolInput: map[string]any{"path": "a"}, Message: "m",
	}
	b, _ := json.Marshal(p)
	if string(b) != `{"detector":"tool-fingerprint","action":"block","streak":3,"fingerprint":"f","toolName":"read","toolInput":{"path":"a"},"message":"m"}` {
		t.Fatalf("payload: %s", b)
	}
	b, _ = json.Marshal(DoomLoopDetectedResult{})
	if string(b) != `{}` {
		t.Fatalf("empty result: %s", b)
	}
	b, _ = json.Marshal(DoomLoopDetectedResult{OverrideAction: DoomLoopActionObserve})
	if string(b) != `{"overrideAction":"observe"}` {
		t.Fatalf("result: %s", b)
	}
	if DoomLoopActionStop.Strength() <= DoomLoopActionBlock.Strength() || DoomLoopAction("x").Strength() != -1 {
		t.Fatal("strength order")
	}
}
