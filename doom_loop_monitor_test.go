package agent

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

func newTestMonitor(t *testing.T, option DoomLoopOption, state any) *DoomLoopMonitor {
	t.Helper()
	monitor := NewDoomLoopMonitor(ResolveDoomLoopOption(option), state)
	if monitor == nil {
		t.Fatal("detection is off")
	}
	return monitor
}

func defaultMonitor(t *testing.T) *DoomLoopMonitor {
	t.Helper()
	return newTestMonitor(t, DoomLoopEnabled(true), nil)
}

func steerMonitor(t *testing.T) *DoomLoopMonitor {
	t.Helper()
	return newTestMonitor(t, DoomLoopConfig{Ladder: DoomLoopLadder{Steer: 2}}, nil)
}

func pathArgs(path string) map[string]any { return map[string]any{"path": path} }

func recordCall(t *testing.T, m *DoomLoopMonitor, tool string, material any, round int) DoomLoopCallRecord {
	t.Helper()
	record, err := m.RecordToolCall(tool, material, round, DoomLoopRecordOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// score renders a record as "streak:action".
func score(record DoomLoopCallRecord) string {
	action := DoomLoopAction("none")
	if record.Verdict != nil {
		action = record.Verdict.Action
	}
	return fmt.Sprintf("%d:%s", record.Streak, action)
}

func expectScore(t *testing.T, label string, record DoomLoopCallRecord, want string) {
	t.Helper()
	if got := score(record); got != want {
		t.Errorf("%s: got %s, want %s", label, got, want)
	}
}

func declareReads(m *DoomLoopMonitor, round int, paths ...string) {
	var calls []DoomLoopRoundCall
	for _, path := range paths {
		calls = append(calls, DoomLoopRoundCall{ToolName: "read", KeyMaterial: pathArgs(path)})
	}
	m.DeclareRound(round, calls)
}

// playRound records one letter per read call, declaring the round first unless
// told not to.
func playRound(t *testing.T, m *DoomLoopMonitor, round int, paths string, declare bool) []DoomLoopCallRecord {
	t.Helper()
	if declare {
		declareReads(m, round, strings.Split(paths, "")...)
	}
	var records []DoomLoopCallRecord
	for _, path := range strings.Split(paths, "") {
		records = append(records, recordCall(t, m, "read", pathArgs(path), round))
	}
	return records
}

func scores(records []DoomLoopCallRecord) string {
	var out []string
	for _, record := range records {
		out = append(out, score(record))
	}
	return strings.Join(out, " ")
}

func jsonRoundTrip(t *testing.T, state DoomLoopState) *DoomLoopState {
	t.Helper()
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var decoded DoomLoopState
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return &decoded
}

func TestDoomLoopFanOutStreaks(t *testing.T) {
	// Each letter is one read call; each string is one round.
	cases := []struct {
		name       string
		undeclared bool
		rounds     []string
		want       []string
	}{
		{"repeated fan-out accumulates", false, []string{"abc", "abc", "abc"},
			[]string{"1:none 1:none 1:none", "2:observe 2:observe 2:observe", "3:block 3:block 3:block"}},
		{"order within a round is irrelevant", false, []string{"abc", "cab", "bca"},
			[]string{"1:none 1:none 1:none", "2:observe 2:observe 2:observe", "3:block 3:block 3:block"}},
		{"changed member runs free, repeated member does not", false, []string{"ab", "ab", "az", "az"},
			[]string{"1:none 1:none", "2:observe 2:observe", "3:block 1:none", "4:block 2:observe"}},
		{"subset round", false, []string{"abc", "ab"},
			[]string{"1:none 1:none 1:none", "2:observe 2:observe"}},
		{"superset round never flags the new call", false, []string{"ab", "ab", "abc"},
			[]string{"1:none 1:none", "2:observe 2:observe", "3:block 3:block 1:none"}},
		{"superset round, permuted", false, []string{"ab", "ab", "cab"},
			[]string{"1:none 1:none", "2:observe 2:observe", "1:none 3:block 3:block"}},
		{"expanding fan-out", false, []string{"a", "ab", "abc", "abcd"},
			[]string{"1:none", "2:observe 1:none", "3:block 2:observe 1:none", "4:block 3:block 2:observe 1:none"}},
		{"single-call rounds", false, []string{"a", "a", "a", "a", "a", "a"},
			[]string{"1:none", "2:observe", "3:block", "4:block", "5:block", "6:stop"}},
		{"different arguments reset the streak", false, []string{"a", "a", "b", "b"},
			[]string{"1:none", "2:observe", "1:none", "2:observe"}},
		{"undeclared fan-out scores per call", true, []string{"ab", "ab"},
			[]string{"1:none 1:none", "2:observe 2:observe"}},
		{"undeclared fan-out, permuted", true, []string{"ab", "ba"},
			[]string{"1:none 1:none", "2:observe 2:observe"}},
		{"undeclared varying round", true, []string{"ba", "bc", "bd"},
			[]string{"1:none 1:none", "2:observe 1:none", "3:block 1:none"}},
		{"undeclared fresh call inherits nothing", true, []string{"a", "ab"},
			[]string{"1:none", "2:observe 1:none"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			monitor := defaultMonitor(t)
			for round, paths := range tc.rounds {
				if got := scores(playRound(t, monitor, round, paths, !tc.undeclared)); got != tc.want[round] {
					t.Errorf("round %d (%s): got %s, want %s", round, paths, got, tc.want[round])
				}
			}
		})
	}
}

func TestDoomLoopToolCallStreaks(t *testing.T) {
	t.Run("verdict payload", func(t *testing.T) {
		monitor := defaultMonitor(t)
		args := map[string]any{"query": "same thing"}
		recordCall(t, monitor, "search", args, 1)
		got := recordCall(t, monitor, "search", args, 2).Verdict
		fingerprint, _ := FingerprintToolCall("search", args)
		want := &DoomLoopVerdict{
			Detector: DoomLoopDetectorToolFingerprint, Action: DoomLoopActionObserve, Streak: 2,
			Fingerprint: fingerprint, ToolName: "search",
			Message: `Doom loop suspected: this exact "search" call has been repeated across consecutive rounds. ` +
				`Repeating it will not change the result. Take a different approach, or explain why repetition is required.`,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})
	t.Run("identical calls in one round count once", func(t *testing.T) {
		monitor := defaultMonitor(t)
		for i := range 6 {
			record := recordCall(t, monitor, "search", pathArgs("p"), 1)
			expectScore(t, "round 1", record, "1:none")
			if record.DuplicateInRound != (i > 0) {
				t.Errorf("call %d: DuplicateInRound = %v", i, record.DuplicateInRound)
			}
		}
		next := recordCall(t, monitor, "search", pathArgs("p"), 2)
		expectScore(t, "round 2", next, "2:observe")
		if next.DuplicateInRound {
			t.Error("the first call of a new round is not a duplicate")
		}
	})
	t.Run("other tools do not reset a streak", func(t *testing.T) {
		monitor := defaultMonitor(t)
		recordCall(t, monitor, "search", pathArgs("x"), 1)
		recordCall(t, monitor, "read_file", pathArgs("/a"), 2)
		expectScore(t, "second search", recordCall(t, monitor, "search", pathArgs("x"), 3), "2:observe")
		recordCall(t, monitor, "read_file", pathArgs("/b"), 4)
		expectScore(t, "third search", recordCall(t, monitor, "search", pathArgs("x"), 5), "3:block")
	})
	t.Run("repeated empty calls", func(t *testing.T) {
		monitor := defaultMonitor(t)
		for round, want := range []string{"1:none", "2:observe", "3:block"} {
			expectScore(t, "empty call", recordCall(t, monitor, "list_tasks", map[string]any{}, round), want)
		}
	})
	t.Run("unhashable key material is an error and records nothing", func(t *testing.T) {
		monitor := defaultMonitor(t)
		_, err := monitor.RecordToolCall("search", map[string]any{"id": big.NewInt(10)}, 1, DoomLoopRecordOptions{})
		if err == nil || !strings.Contains(err.Error(), "bigint") {
			t.Errorf("got %v, want a bigint error", err)
		}
		if state := monitor.State(); len(state.Tools) != 0 {
			t.Errorf("recorded %+v", state.Tools)
		}
	})
	t.Run("server-tool records cannot block", func(t *testing.T) {
		monitor := defaultMonitor(t)
		options := DoomLoopRecordOptions{DisallowBlock: true, Detector: DoomLoopDetectorServerToolFingerprint}
		var last DoomLoopCallRecord
		for round := range 3 {
			last, _ = monitor.RecordToolCall("server:web_search_call", pathArgs("x"), round, options)
		}
		expectScore(t, "third record", last, "3:observe")
		if last.Verdict == nil || last.Verdict.Detector != DoomLoopDetectorServerToolFingerprint {
			t.Errorf("got %+v", last.Verdict)
		}
	})
	t.Run("key material keeps its declared identity when mutated", func(t *testing.T) {
		monitor := defaultMonitor(t)
		args := pathArgs("a")
		monitor.DeclareRound(0, []DoomLoopRoundCall{{"read", args}, {"write", args}})
		args["path"] = "mutated"
		for _, tool := range []string{"read", "write"} {
			want, _ := FingerprintToolCall(tool, pathArgs("a"))
			if got := recordCall(t, monitor, tool, args, 0).Fingerprint; got != want {
				t.Errorf("%s: got %s, want the declared %s", tool, got, want)
			}
		}
	})
}

func TestDoomLoopNonMembers(t *testing.T) {
	fallback := map[string]any{"size": "fallback-identity"}
	// Every round declares read(a) plus an unhashable call, which is dropped.
	declare := func(m *DoomLoopMonitor, round int) {
		m.DeclareRound(round, []DoomLoopRoundCall{
			{"read", pathArgs("a")},
			{"read", map[string]any{"size": big.NewInt(1)}},
		})
	}

	t.Run("a first appearance inherits nothing", func(t *testing.T) {
		logged := captureDoomLoopLog(t)
		monitor := defaultMonitor(t)
		for round, want := range []string{"1:none", "2:observe", "3:block"} {
			declare(monitor, round)
			expectScore(t, "member", recordCall(t, monitor, "read", pathArgs("a"), round), want)
		}
		expectScore(t, "non-member", recordCall(t, monitor, "read", fallback, 2), "1:none")
		if !strings.Contains(logged.String(), `could not fingerprint a "read" call while declaring round 0`) {
			t.Errorf("no warning for the dropped call: %q", logged)
		}
	})
	for _, fallbackFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("both accumulate, fallbackFirst=%v", fallbackFirst), func(t *testing.T) {
			captureDoomLoopLog(t)
			monitor := defaultMonitor(t)
			for round, want := range []string{"1:none", "2:observe", "3:block", "4:block"} {
				declare(monitor, round)
				order := []map[string]any{pathArgs("a"), fallback}
				if fallbackFirst {
					slices.Reverse(order)
				}
				for _, material := range order {
					expectScore(t, fmt.Sprint(material), recordCall(t, monitor, "read", material, round), want)
				}
			}
		})
	}
	t.Run("persisted evidence stays with the call that earned it", func(t *testing.T) {
		captureDoomLoopLog(t)
		monitor := defaultMonitor(t)
		for round := range 2 {
			declare(monitor, round)
			recordCall(t, monitor, "read", pathArgs("a"), round)
			recordCall(t, monitor, "read", fallback, round)
		}
		state := monitor.State()
		member, _ := FingerprintToolCall("read", pathArgs("a"))
		if got := state.Tools["read"].Fingerprint; got != member {
			t.Errorf("the streak is paired with %s, want the member %s", got, member)
		}
		for _, tc := range []struct {
			material map[string]any
			want     string
		}{{fallback, "3:block"}, {pathArgs("never-seen"), "1:none"}, {pathArgs("a"), "3:block"}} {
			resumed := newTestMonitor(t, DoomLoopEnabled(true), state)
			expectScore(t, fmt.Sprint(tc.material), recordCall(t, resumed, "read", tc.material, 0), tc.want)
		}
	})
	t.Run("a disappearing phantom does not cost the recorded call its count", func(t *testing.T) {
		monitor := defaultMonitor(t)
		for round, want := range []string{"1:none", "2:observe", "3:block", "4:block"} {
			if round < 2 {
				declareReads(monitor, round, "a", "phantom")
			} else {
				declareReads(monitor, round, "a")
			}
			expectScore(t, "real call", recordCall(t, monitor, "read", pathArgs("a"), round), want)
		}
	})
}

func TestDoomLoopVerdictMessages(t *testing.T) {
	// Steer guidance is deduplicated by exact text, so each fact must render
	// one string per round.
	messages := func(records []DoomLoopCallRecord) (all []string, distinct []string) {
		for _, record := range records {
			if record.Verdict != nil {
				all = append(all, record.Verdict.Message)
				if !slices.Contains(distinct, record.Verdict.Message) {
					distinct = append(distinct, record.Verdict.Message)
				}
			}
		}
		return all, distinct
	}
	wide := "ABCDEFGHIJKLMNOPQRST"
	cases := []struct {
		name     string
		rounds   []string
		verdicts int
		contains []string // one per distinct message, in order
	}{
		{"repeated fan-out", []string{"abc", "abc"}, 3, []string{"was invoked in 2 consecutive rounds with the same set of 3 parallel calls"}},
		{"staggered per-call counts", []string{"a", "ab", "abc", "abcd"}, 3, []string{`this exact "read" call has been repeated`}},
		{"two facts, two messages", []string{"a", "ab", "ab"}, 2, []string{`this exact "read" call has been repeated`, "same set of 2 parallel calls"}},
		{"wide round widened by one", []string{wide, wide, wide + "!"}, 20, []string{`this exact "read" call has been repeated`}},
		{"wide round identity is summarized", []string{wide, wide}, 20, []string{"+17 more…"}},
		{"single-call round names the fingerprint", []string{"a", "a"}, 1, []string{"with identical arguments (fingerprint "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			monitor := steerMonitor(t)
			var last []DoomLoopCallRecord
			for round, paths := range tc.rounds {
				last = playRound(t, monitor, round, paths, true)
			}
			all, distinct := messages(last)
			if len(all) != tc.verdicts || len(distinct) != len(tc.contains) {
				t.Fatalf("got %d verdicts with messages %q, want %d verdicts and %d messages", len(all), distinct, tc.verdicts, len(tc.contains))
			}
			for i, want := range tc.contains {
				if !strings.Contains(distinct[i], want) {
					t.Errorf("message %d: got %q, want it to contain %q", i, distinct[i], want)
				}
			}
		})
	}
	t.Run("undeclared round", func(t *testing.T) {
		monitor := defaultMonitor(t)
		for round := range 4 {
			if _, distinct := messages(playRound(t, monitor, round, "ab", false)); len(distinct) > 1 {
				t.Errorf("round %d rendered %q", round, distinct)
			}
		}
	})
}

func TestDoomLoopStateResume(t *testing.T) {
	t.Run("fan-out accumulates across per-turn processes", func(t *testing.T) {
		var wire *DoomLoopState
		for turn, want := range []string{"1:none", "2:observe", "3:block", "4:block"} {
			monitor := newTestMonitor(t, DoomLoopEnabled(true), wire)
			for _, record := range playRound(t, monitor, 0, "abc", true) {
				expectScore(t, fmt.Sprintf("turn %d", turn), record, want)
			}
			wire = jsonRoundTrip(t, monitor.State())
		}
	})
	t.Run("steady fan-out omits call streaks, and each member keeps its own", func(t *testing.T) {
		monitor := defaultMonitor(t)
		playRound(t, monitor, 0, "abc", true)
		playRound(t, monitor, 1, "abc", true)
		state := monitor.State()
		saved := state.Tools["read"]
		if saved.Streak != 2 || len(saved.RoundFingerprints) != 3 || saved.CallStreaks != nil {
			t.Errorf("got %+v, want streak 2, a set of 3, and no call streaks", saved)
		}
		for path, want := range map[string]string{"a": "3:block", "b": "3:block", "c": "3:block", "z": "1:none"} {
			resumed := newTestMonitor(t, DoomLoopEnabled(true), state)
			expectScore(t, path, playRound(t, resumed, 0, path, true)[0], want)
		}
	})
	t.Run("a shrunk round keeps its per-call evidence", func(t *testing.T) {
		monitor := defaultMonitor(t)
		playRound(t, monitor, 0, "wg", true)
		expectScore(t, "before save", playRound(t, monitor, 1, "w", true)[0], "2:observe")
		wire := jsonRoundTrip(t, monitor.State())
		if saved := wire.Tools["read"]; saved.Streak != 1 || len(saved.CallStreaks) != 1 {
			t.Errorf("got %+v, want a reset round streak with explicit call streaks", saved)
		}
		expectScore(t, "live", playRound(t, monitor, 2, "w", true)[0], "3:block")
		resumed := newTestMonitor(t, DoomLoopEnabled(true), wire)
		expectScore(t, "resumed", playRound(t, resumed, 0, "w", true)[0], "3:block")
	})
	t.Run("single calls and text persist minimally", func(t *testing.T) {
		monitor := defaultMonitor(t)
		if got, _ := json.Marshal(monitor.State()); string(got) != `{"tools":{}}` {
			t.Errorf("empty state: got %s", got)
		}
		recordCall(t, monitor, "search", pathArgs("x"), 1)
		monitor.RecordAssistantText("I am stuck.")
		fingerprint, _ := FingerprintToolCall("search", pathArgs("x"))
		want := `{"tools":{"search":{"fingerprint":"` + fingerprint + `","streak":1}},` +
			`"text":{"fingerprint":"37c38ab53f4c3570d8baf87392cb035ef8b2ad98ca1c1e083ea84184173911aa","streak":1}}`
		got, _ := json.Marshal(monitor.State())
		if string(got) != want {
			t.Errorf("got %s, want %s", got, want)
		}
		resumed := newTestMonitor(t, DoomLoopEnabled(true), json.RawMessage(got))
		expectScore(t, "tool", recordCall(t, resumed, "search", pathArgs("x"), 1), "2:observe")
		if verdict := resumed.RecordAssistantText("I am stuck."); verdict == nil || verdict.Streak != 2 {
			t.Errorf("text: got %+v, want streak 2", verdict)
		}
	})
	t.Run("a snapshot is isolated from the live detector", func(t *testing.T) {
		monitor := defaultMonitor(t)
		playRound(t, monitor, 0, "ab", true)
		playRound(t, monitor, 1, "ab", true)
		saved := monitor.State()
		want, _ := json.Marshal(saved)
		saved.Tools["read"].RoundFingerprints[0] = "INJECTED"
		delete(saved.Tools, "read")
		// Compared directly, because per-call streaks would mask a corrupted
		// round set in the scores below.
		if got, _ := json.Marshal(monitor.State()); string(got) != string(want) {
			t.Errorf("live state changed: got %s, want %s", got, want)
		}
		if got := scores(playRound(t, monitor, 2, "ab", true)); got != "3:block 3:block" {
			t.Errorf("got %s", got)
		}
	})
	t.Run("restored state is isolated from its source", func(t *testing.T) {
		monitor := defaultMonitor(t)
		playRound(t, monitor, 0, "ab", true)
		playRound(t, monitor, 1, "ac", true)
		source := monitor.State()
		want, _ := json.Marshal(source)
		resumed := newTestMonitor(t, DoomLoopEnabled(true), &source)
		playRound(t, resumed, 0, "ac", true)
		if got, _ := json.Marshal(source); string(got) != string(want) {
			t.Errorf("the resumed monitor changed its source: got %s, want %s", got, want)
		}
	})
	t.Run("engine-owned fields survive serialization", func(t *testing.T) {
		in := `{"tools":{},"stopVerdict":{"detector":"text-streak","action":"stop","streak":6,"fingerprint":"f","message":"m"},"pendingSteer":["a","b"],"escalationsUsed":1}`
		var state DoomLoopState
		if err := json.Unmarshal([]byte(in), &state); err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(state); string(got) != in {
			t.Errorf("got %s, want %s", got, in)
		}
	})
	t.Run("a tool named __proto__ is ordinary data", func(t *testing.T) {
		monitor := newTestMonitor(t, DoomLoopEnabled(true), json.RawMessage(`{"tools":{"__proto__":{"fingerprint":"x","streak":999}}}`))
		expectScore(t, "unrelated tool", recordCall(t, monitor, "unrelated", pathArgs("x"), 1), "1:none")
		recordCall(t, monitor, "__proto__", map[string]any{}, 1)
		expectScore(t, "__proto__", recordCall(t, monitor, "__proto__", map[string]any{}, 2), "2:observe")
		if _, ok := jsonRoundTrip(t, monitor.State()).Tools["__proto__"]; !ok {
			t.Error("__proto__ was lost in serialization")
		}
	})
}

func TestDoomLoopCorruptState(t *testing.T) {
	fingerprint, _ := FingerprintToolCall("read", pathArgs("a"))
	entry := func(fields string) string {
		return `{"tools":{"read":{"fingerprint":"` + fingerprint + `",` + fields + `}}}`
	}
	cases := []struct {
		name  string
		state string
		want  string // the score of a resumed read(a)
	}{
		{"legacy entry", entry(`"streak":2`), "3:block"},
		{"legacy entry for another call", `{"tools":{"read":{"fingerprint":"other","streak":2}}}`, "1:none"},
		{"malformed set", entry(`"streak":2,"roundFingerprints":[1,{},null]`), "3:block"},
		{"negative streak", entry(`"streak":-50`), "2:observe"},
		{"fractional streak", entry(`"streak":2.9`), "3:block"},
		{"absurd streak", entry(`"streak":1e300`), "1000001:stop"},
		{"one malformed count", entry(`"streak":1,"callStreaks":{"` + fingerprint + `":2.5,"x":"y","z":-1}`), "3:block"},
		{"non-numeric streak", entry(`"streak":"2"`), "1:none"},
		{"non-object tools", `{"tools":7,"text":[],"stopVerdict":1,"pendingSteer":"x","escalationsUsed":-2}`, "1:none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var typed DoomLoopState
			if err := json.Unmarshal([]byte(tc.state), &typed); err != nil {
				t.Fatalf("corrupt state must not fail decoding: %v", err)
			}
			var generic map[string]any
			if err := json.Unmarshal([]byte(tc.state), &generic); err != nil {
				t.Fatal(err)
			}
			for _, state := range []any{typed, &typed, generic, json.RawMessage(tc.state), []byte(tc.state)} {
				monitor := newTestMonitor(t, DoomLoopEnabled(true), state)
				expectScore(t, fmt.Sprintf("%T", state), recordCall(t, monitor, "read", pathArgs("a"), 0), tc.want)
			}
		})
	}
	for _, state := range []any{"not an object", json.RawMessage(`[]`), []byte(`{`), 5} {
		t.Run(fmt.Sprintf("ignored: %v", state), func(t *testing.T) {
			logged := captureDoomLoopLog(t)
			monitor := newTestMonitor(t, DoomLoopEnabled(true), state)
			expectScore(t, "fresh state", recordCall(t, monitor, "read", pathArgs("a"), 1), "1:none")
			if !strings.Contains(logged.String(), "Ignoring invalid persisted doom-loop state") {
				t.Errorf("no warning: %q", logged)
			}
		})
	}
	t.Run("non-object JSON in a containing document", func(t *testing.T) {
		logged := captureDoomLoopLog(t)
		var document struct{ DoomLoop *DoomLoopState }
		if err := json.Unmarshal([]byte(`{"DoomLoop":"corrupt"}`), &document); err != nil || logged.Len() == 0 {
			t.Errorf("got error %v, log %q; want a warning only", err, logged)
		}
	})
}

func TestDoomLoopAssistantText(t *testing.T) {
	expect := func(t *testing.T, got *DoomLoopVerdict, detector DoomLoopDetectorKind, action DoomLoopAction, streak int) {
		t.Helper()
		if got == nil || got.Detector != detector || got.Action != action || got.Streak != streak {
			t.Errorf("got %+v, want %s %s at %d", got, detector, action, streak)
		}
	}
	t.Run("one response can stop the run", func(t *testing.T) {
		got := defaultMonitor(t).RecordAssistantText(repeatText("I am stuck.", 20))
		expect(t, got, DoomLoopDetectorTextRepetition, DoomLoopActionStop, 20)
		if want := `Doom loop suspected: the response repeats "I am stuck." 20 times in a row. Stop repeating and take a different approach.`; got.Message != want {
			t.Errorf("got message %q", got.Message)
		}
	})
	t.Run("identical steps build a streak that cannot block", func(t *testing.T) {
		monitor := defaultMonitor(t)
		if got := monitor.RecordAssistantText("Let me try that again."); got != nil {
			t.Errorf("first step: got %+v", got)
		}
		for streak := 2; streak <= 5; streak++ {
			expect(t, monitor.RecordAssistantText("Let me try that again."), DoomLoopDetectorTextStreak, DoomLoopActionObserve, streak)
		}
		expect(t, monitor.RecordAssistantText("Let me try that again."), DoomLoopDetectorTextStreak, DoomLoopActionStop, 6)
	})
	t.Run("whitespace differences and blank steps are ignored", func(t *testing.T) {
		monitor := defaultMonitor(t)
		monitor.RecordAssistantText("Retrying   the\nsame plan.")
		monitor.RecordAssistantText("")
		monitor.RecordAssistantText("  \n ")
		expect(t, monitor.RecordAssistantText("Retrying the same plan."), DoomLoopDetectorTextStreak, DoomLoopActionObserve, 2)
	})
	t.Run("within-response wins ties, the stronger action wins otherwise", func(t *testing.T) {
		monitor := defaultMonitor(t)
		looping := repeatText("wait for it", 4)
		for range 5 {
			expect(t, monitor.RecordAssistantText(looping), DoomLoopDetectorTextRepetition, DoomLoopActionObserve, 4)
		}
		expect(t, monitor.RecordAssistantText(looping), DoomLoopDetectorTextStreak, DoomLoopActionStop, 6)
	})
	t.Run("documented miss: paraphrases", func(t *testing.T) {
		monitor := defaultMonitor(t)
		for _, text := range []string{"I am unable to find the file.", "I cannot locate the file.", "The file cannot be found."} {
			if got := monitor.RecordAssistantText(text); got != nil {
				t.Errorf("%q: got %+v", text, got)
			}
		}
	})
	t.Run("disabled", func(t *testing.T) {
		monitor := newTestMonitor(t, DoomLoopConfig{Text: &DoomLoopTextOptions{Enabled: pointerTo(false)}}, nil)
		if got := monitor.RecordAssistantText(repeatText("loop", 30)); got != nil {
			t.Errorf("got %+v", got)
		}
	})
	t.Run("reset clears text but not tool streaks", func(t *testing.T) {
		monitor := defaultMonitor(t)
		monitor.RecordAssistantText("still waiting")
		recordCall(t, monitor, "read", pathArgs("a"), 0)
		monitor.ResetTextStreak()
		if got := monitor.RecordAssistantText("still waiting"); got != nil {
			t.Errorf("got %+v, want a fresh text streak", got)
		}
		expectScore(t, "tool", recordCall(t, monitor, "read", pathArgs("a"), 1), "2:observe")
	})
}

func TestDoomLoopEscalationBudget(t *testing.T) {
	config := func(maxEscalations int) DoomLoopConfig {
		return DoomLoopConfig{
			Ladder:     DoomLoopLadder{Observe: 1, Escalate: 2, Block: 5, Stop: 8},
			Escalation: &DoomLoopEscalationConfig{Model: "openai/gpt-5", MaxEscalations: maxEscalations},
		}
	}
	t.Run("fires until consumed, then falls through", func(t *testing.T) {
		monitor := newTestMonitor(t, config(1), nil)
		for round, want := range []string{"1:observe", "2:escalate", "3:escalate"} {
			expectScore(t, "unconsumed", recordCall(t, monitor, "search", pathArgs("same"), round), want)
		}
		monitor.ConsumeEscalation()
		if monitor.CanEscalate() {
			t.Error("the budget should be spent")
		}
		expectScore(t, "spent", recordCall(t, monitor, "search", pathArgs("same"), 3), "4:observe")
		expectScore(t, "block is unaffected", recordCall(t, monitor, "search", pathArgs("same"), 4), "5:block")
	})
	t.Run("text verdicts can escalate", func(t *testing.T) {
		monitor := newTestMonitor(t, config(1), nil)
		monitor.RecordAssistantText("hm")
		if got := monitor.RecordAssistantText("hm"); got == nil || got.Action != DoomLoopActionEscalate {
			t.Errorf("got %+v, want escalate", got)
		}
	})
	t.Run("the spent budget survives a resume", func(t *testing.T) {
		monitor := newTestMonitor(t, config(2), nil)
		monitor.ConsumeEscalation()
		wire := jsonRoundTrip(t, monitor.State())
		if wire.EscalationsUsed != 1 {
			t.Errorf("got %d used, want 1", wire.EscalationsUsed)
		}
		resumed := newTestMonitor(t, config(2), wire)
		if !resumed.CanEscalate() {
			t.Error("one escalation should remain")
		}
		resumed.ConsumeEscalation()
		if resumed.CanEscalate() {
			t.Error("no escalation should remain")
		}
	})
	t.Run("unconfigured", func(t *testing.T) {
		if defaultMonitor(t).CanEscalate() {
			t.Error("a monitor without a mechanism cannot escalate")
		}
	})
}

func TestDoomLoopMonitorConcurrentUse(t *testing.T) {
	monitor := defaultMonitor(t)
	const width = 16
	for round := range 3 {
		var calls []DoomLoopRoundCall
		for i := range width {
			calls = append(calls, DoomLoopRoundCall{"read", map[string]any{"path": i}})
		}
		monitor.DeclareRound(round, calls)
		records := make([]DoomLoopCallRecord, width)
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Go(func() {
				records[i], _ = monitor.RecordToolCall(call.ToolName, call.KeyMaterial, round, DoomLoopRecordOptions{})
				monitor.RecordAssistantText(fmt.Sprint("step ", i))
				monitor.ResetTextStreak()
				monitor.CanEscalate()
				monitor.State()
			})
		}
		wg.Wait()
		// A declared round scores the same in any arrival order.
		want := []string{"1:none", "2:observe", "3:block"}[round]
		for _, record := range records {
			expectScore(t, fmt.Sprintf("round %d", round), record, want)
		}
	}
}
