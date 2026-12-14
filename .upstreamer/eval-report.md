# Port Parity Eval — Go

## Verdict: PASS WITH WARNINGS

I found no blocking parity gap. The 0.8.0 → 1.3.2 delta (`680bceb..1a07d67`,
`packages/agent/`) is faithfully ported in the areas this eval treats as
load-bearing:

- the tool loop and its stop and final-turn paths;
- approval and HITL ordering;
- the state contract;
- interruption;
- hooks;
- streaming error propagation;
- async (background and deferred) tools;
- doom-loop detection.

All eight named security fixes (#94, #131, #143, #160, #162, #177, #179, #180)
are implemented. Each one has Go tests that check behavior an upstream user can
observe, and they pass under `-race`.

The earlier eval round's blocker (B1: `interruptedBy` was ignored by the loop)
is fixed and tested. Its main warnings are also resolved:

- W1: `ExecuteToolLoop` now has the async-lifecycle guard and tests.
- W2: a failing call no longer fails the round (allSettled semantics).
- W4: the server-tool identity key set now matches upstream.
- W5: the getters honor `ctx`.
- W6 and W7: documented.
- W8: the stale changelog note is gone.

What remains is untested edge cases inside features whose main changed behavior
is tested, a handful of pre-existing undocumented divergences, and a contract
clarification for MCP.

---

## Scope & method

- **Upstream:** `tmp/upstreamer/upstream`, `680bceb..1a07d67`, in
  `packages/agent/src` and `tests/unit`.
  - That is 87 commits.
  - It adds about 17k lines in `src`, of which about 4k are in `src/mcp/`, and
    about 34k lines of tests.
  - I used CHANGELOG 0.9.0–1.3.2 as the checklist.
- **This repo:** the uncommitted working tree on top of `a364988`. That is 29
  modified files and about 44 new `.go` files. `.upstreamer/state.yaml` was not
  advanced (it is still `680bceb`).
- **Gates I ran myself:**
  - `go test -race -count=1 ./...` → `ok` (5.0s).
  - `go test -race -count=3 ./...` → `ok` (stable).
  - `.upstreamer/scripts/verify.sh`:
    - First run: 4 failures. The cause was in the environment, not the port:
      `TMPDIR` points to `tmp/upstreamer`, which is inside the module, so
      `./...` matched a `go-build*/b187` work dir and reported `[build failed]`.
    - Re-run: `PASS: 0 failures`.
    - Coverage is 84.8% against a floor of 83.5%. The floor was raised from
      72.0, never lowered.
    - All 24 required symbols are present and covered. The go-sdk pin is
      v0.5.4, the `service_tier` pin is kept, and there are no TS artifacts.
    - The advisory parity note lists only `startup-*` (no Go analog, and
      documented).
- **Go code I read:**
  - `model_result.go`: `CallModel`, `run`, `execute`, `checkForInterruption`,
    `consumeCreateResponse`, `sendTurn`, `shouldStopExecution`, and the
    final-response path.
  - `model_result_approval.go`: `handleApprovalCheck`,
    `processApprovalDecisions`, `continueWithUnsentResults`.
  - `model_result_tools.go`: `executeToolForUnsentResult`,
    `executeAutoApproveTools`.
  - `model_result_toolchoice.go`.
  - `hooks_emit.go`: `executeHandlerChain` and the async-timeout cancel.
  - `resume_tool_results.go`: ownership, fingerprint and `owned` status logic.
  - `tool.go`: `fingerprint`, `parseAgainstOutputSchema`, `MarkMcp`.
  - `stream_transformers.go`, `conversation_state.go`, `async_params.go`,
    `model_result_doom.go` (`serverToolIdentity`), `tool_orchestrator.go`.
- **Upstream I compared against:**
  - `executeToolsIfNeeded` (`model-result.ts` around line 6630–6800),
    `checkForInterruption`, `shouldStopExecution`, and the ModelResult
    constructor's decision validation.
  - The #143 diff (`844845f`), `buildToolTimeoutOutcome`, and `user-agent.ts`.
  - The test files listed in the table below, read assertion by assertion
    where they touch the focus areas.
- **Port changelog:** I used `upstreamer-changelog.md` only as the list of
  claimed divergences. I read the run log last.

---

## Findings — BLOCKING

None.

---

## Findings — WARNINGS

### W1. MCP scope needs a contract amendment (documented divergence)

- **What moved:** #102 moved the full MCP integration into
  `packages/agent/src/mcp/` (`@openrouter/agent/mcp`). It brought follow-up
  fixes #140, #146, #148, and part of #178 (the MCP `callTool` abort).
- **The contract's wording:** Scope excludes `packages/mcp/` *by path*, so
  taken literally this code is now in scope.
- **What the port did:**
  - It did not port `createMCPTools`, connection, cache, rehydrate,
    elicitation, or resource tools.
  - It did port the tool-level surface: `MarkMcp(tool, MarkMcpOptions)`
    (loop key, `McpToolAnnotations`, `WireInputSchema`), `McpAnnotationsOf`,
    and `Source`.
  - It documented the omission in a compatibility note.
- **Judgment:** this follows the contract's stated intent ("Do not begin
  porting it as a side effect of a sync. Adding it is a deliberate contract
  change"), so it is not blocking.
- **The stated reason is weak:** "the Go substrate has no MCP client" is true
  of `go-sdk`, but Go MCP clients exist.
- **Action:** amend Scope to say `packages/agent/src/mcp/` is out of scope, or
  plan it as a deliberate contract change. Upstream `tests/unit/mcp/*`
  (17 files) and `tool-cancellation` "aborts the signal passed to MCP
  client.callTool" have no Go counterpart, by consequence.

### W2. Delta edge cases implemented but with no Go test

Each item below is implemented in Go (I verified the code). The main behavior
of each feature is tested, but these specific upstream cases are not.

| Upstream case (file) | Go code | Gap |
| --- | --- | --- |
| "re-arms when a dynamic forced choice resolves to a different semantic value" / "re-arms the same dynamic forced choice after an unforced turn" (tool-choice-relaxation) | `toolChoicePolicy.applyResolved` re-arms on a changed `configuredKey` and clears it on an unforced dispatch | Untested. Go only reaches it through `NextTurnParams.toolChoice`, because Go has no dynamic `ToolChoice` param (see W4). |
| ".resolve() with run config relaxes a previously satisfied required toolChoice"; "does not commit a dynamic auto transition when deferred execution pauses before dispatch" (async-tool-deferred) | `ConsumedForcedToolChoiceKey` is persisted on the async pause | Untested |
| ".resolve() preserves a coexisting non-async pause status (awaiting_approval)"; ".resolve() ignores orphaned tasks when deciding awaiting_async_tools" (async-tool-deferred) | `resume_tool_results.go`: `owned` and `!p.Orphaned` | Untested |
| "enforces per-tool timeoutMs when resuming an approved **background** tool" (tool-cancellation, #178) | `settleAsyncInvocationAsUnsent` with `o.timeout` | Only the sync per-tool and run-level resume cases are tested (`TestToolCancellationTimeoutOnApprovalResume`) |
| model-result-replay-compaction (6 cases) | `CallModelInput.StreamReplay` is wired into the stream options at `model_result.go:133`/`:140` | Only the unit-level `ReusableStream` and broadcaster cases are tested; nothing drives it through `CallModel` |
| doom-loop-remediation: "text stop on a response that ALSO carries tool calls leaves no dangling function_call", "6-wide identical fan-out … zero detections", "ON→OFF stale blob inert", "doom-stop armed while executing approved calls makes no unsent-results request"; doom-loop-escalation (16 cases, about 3 ported) | Implemented (`sealDoomLoopStop`; the `m.doom.stop` check in `processApprovalDecisions`) | Partial |
| tool-name-events: `Name` on HITL auto-resolve and on rejected/error `tool.result` events | `broadcastToolResult(id, call.Name, …)` | Not asserted |
| stop-conditions: "propagates rejections from failing conditions" | `IsStopConditionMet` | Untested |

### W3. Pre-existing undocumented divergences (not introduced by this delta)

- **`ConversationState` JSON shape** (`tool_types.go:255`):
  - Top-level fields have no JSON tags, so the persisted keys are Go names
    (`Messages`, `Status`, `PendingToolCalls`, and so on).
  - Fields added in this delta follow the same convention (`PendingAsyncTools`,
    `SettledAsyncCallIDs`, `DoomLoop`, `ConsumedForcedToolChoiceKey`).
  - Nested `PendingAsyncTool` entries use upstream camelCase keys, as the test
    `TestDeferredStateRoundTripsAsyncFields` confirms.
  - Round trips are stable within Go, but a state blob is not interchangeable
    with a TS one, and the mixed casing is not documented.
- **`ExecuteToolLoop`** (`tool_orchestrator.go`) is a single-round helper with
  signature `(ctx, tools, calls, store)`. Upstream `executeToolLoop` is a
  multi-round loop that calls the model and applies `nextTurnParams` to the
  conversation.
  - The delta-specific behavior is now ported and tested: the async refusal
    and the manual/HITL filtering.
  - The structural difference is not documented.
  - Upstream cases with no Go counterpart: "loops until the model stops",
    "applies nextTurnParams input changes to the conversation", and
    "keeps conversation input aligned".
- **Dynamic params:** upstream lets any `CallModelInput` field be a function of
  the turn context. Go only has `ModelFunc` and `InstructionsFunc`, so
  `ToolChoice`, `Temperature` and the rest cannot be dynamic. This is not
  documented.

### W4. Output stripping is weaker than Zod's default (documented)

- **What #180 does upstream:** HITL and `onResponseReceived` output is passed
  through `validation.data`. A plain `z.object` strips unknown keys by default.
- **What Go does:** it strips keys only when the hand-written `OutputSchema`
  map declares `additionalProperties: false` (`tool.go:552`
  `parseAgainstOutputSchema`).
- **Risk:** a typical Go user schema without that key still forwards extra
  fields to the model.
- **Status:** documented as a compatibility note. The README or doc comment
  should tell users to set `additionalProperties: false` to get the
  security-relevant strip.

### W5. Test hygiene

- **Timing-based tests.** `async_tool_background_test.go` uses `time.Sleep`
  for work durations and polling (lines 233, 565, 838, 977). Line 977 is a
  peak-concurrency measurement, which can flake under load. Three `-race`
  runs were stable.
- **The verify harness.** `verify.sh` runs `./...` with `TMPDIR` inside the
  module tree. I hit one spurious failure from a `go-build` work dir. The fix
  is to exclude `tmp/` from the package pattern, or point `TMPDIR` outside
  the repo. This is a harness issue, not a port issue.

---

## Verified as faithful

| Area | Upstream | Go | Test(s) |
| --- | --- | --- | --- |
| #177 non-completed responses never run tools | `isResponseCompleted` gate; `response.incomplete` is terminal; `response.failed` throws | `ResponseHasToolCalls` / `ExtractToolCallsFromResponse` gate on `IsResponseCompleted`; `consumeCreateResponse` | `non_completed_response_tool_calls_test.go` (8 funcs: initial, streaming incomplete, completed event with cancelled status, failed → error, follow-up, truncated batch, positive control) |
| #143 stopWhen before approval | `skipAutoExecution = allowFinalResponse === false && shouldStopExecution()` | `skipAuto`, then `CreateRejectedResult("Tool execution skipped: stop condition met")` | `stop_when_before_approval_test.go` |
| #94 gate on the final-response path; parsed predicate args; once per occurrence | `handleApprovalCheck` at the final-response site | `model_result.go` final path calls `handleApprovalCheck`; `ToolRequiresApproval` decodes args; `gateKey` | `TestAGRAllowFinalResponse*`, `TestAGRToolPredicate*`, `TestAGRDuplicateIdenticalCallsGatedSeparately`, `TestAGRPermissionRequestOncePerOccurrence…` |
| #131 dedupe, conflict error, decisions require state, decision-less resume stays paused, paused-error getters | constructor validation; `staysPausedWithoutDecisions`; `pausedError` | `CallModel` validation; `staysPausedWithoutDecisions`; `buildPausedError`; `streamErr()` | `TestAGR{ApprovedIDListedTwice…, ApprovedAndRejectedSameID…, DecisionsWithoutState…, ResumeAwaitingApprovalWithoutDecisions…, PausedResumeStreamsReportAwaitingError, AwaitingErrorCapsPendingIDs, AwaitingHITL…, StrandedPausedState…}` |
| Mixed-turn ordering | auto outputs recorded before the pause; `function_call` then output on resume | `handleApprovalCheck` writes `UnsentToolResults` before `saveState`; `continueWithUnsentResults` appends after the call items | `orchestration_test.go`, `TestAGRPreToolUseAppliedPendingCallNotRehookedOnResume` |
| #160 an aborted blocking chain fails closed | `executeHandlerChain` | `hooks_emit.go:139-149`; async-timeout `cancel` via `onAsyncTimeout` | `TestHPIAborted*` (including through `CallModel`) |
| #162 duplicate names | `assertUniqueClientToolNames` | `AssertUniqueClientToolNames` in `CallModel` | `duplicate_tool_names_test.go` (including resume; server tools ignored) |
| #179 parsed input to hooks; structured `UserPromptSubmit` | `resolveHookToolInput`, `extractPromptAndApplier` | `resolveHookToolInput`, `latestUserPrompt`, `applyMutatedPrompt` | `hooks_parsed_input_test.go` (13 funcs) |
| #180 fingerprint ownership; HITL strip | `toolFingerprint`, `assertTaskOwnership`, `validation.data` | `TypedTool.fingerprint`, `assertToolFingerprintMatch`, `parseAgainstOutputSchema` | `TestDeferredFingerprintMismatchRejected` (resolve, fail, cancel, ResumeToolResults, and an equivalent tool after a JSON round trip), `hitl_output_validation_test.go` |
| #178 tool timeouts | `buildToolTimeoutOutcome` ("timed out after Nms", `tool_timeout`) | `toolTimeoutError` (same text and code); `raceDeadline` on the round and resume paths | `tool_cancellation_test.go`, `TestAsyncBackgroundTimeout*` |
| #153 / #155 / #161 | nextTurnParams on successful calls only; `toModelOutput` with parsed input and on resume; context setters validate | `out.executed`; `unsentModelOutput`; context-schema setters | `next_turn_params_test.go` (block, deny, invalid, type error, execute error, timeout, mutated), `to_model_output_parity_test.go`, `tool_context_schema_test.go` |
| Interruption | `checkForInterruption` at the top of each iteration → `interrupted`, `partialResponse`, `SessionEnd(user)`, tool-choice reset | `checkForInterruption` (`model_result.go:730`) | `interruption_test.go` (ports the hooks-session-lifecycle and tool-choice-relaxation cases) |
| Streaming errors reach every consumer | — | the `run()` defer completes all six streams with `streamErr()` | `model_result_test.go`, `TestNonCompletedStreamingFailedEventSurfacesError`, `TestAGRPausedResumeStreamsReportAwaitingError` |
| Hooks: SessionEnd and drain on every exit; per-emit session id | `finally` | `run()` defer → `finishHooksSession`; `hookEmitOptions` | `model_result_hooks_test.go`, `TestHPISessionEndReasons` |
| Stop-condition step semantics | `allToolExecutionRounds` | `m.steps` = executed rounds (`recordRound`) | `TestFinishReasonIsObservesRealRunStatus`, `tool_choice_relaxation_test.go` |
| Doom-loop engine | `doom-loop.ts`, conformance vectors | `doom_loop.go`; `testdata/doom-loop-fingerprints.json` is byte-identical to upstream | `TestDoomLoopFingerprintVectors` and 47 more funcs |
| State versioning | additive v1 fields | `ConversationStateVersion` unchanged; new fields additive | `conversation_state_test.go`, `TestDeferredStateRoundTripsAsyncFields`, `TestDoomLoopStateRoundTrip` |

---

## Test parity table (upstream unit tests added or changed in the delta)

| Upstream file | Go counterpart | Status |
| --- | --- | --- |
| non-completed-response-tool-calls, max-output-tokens-truncation | non_completed_response_tool_calls_test.go | Covered |
| stop-when-before-approval | stop_when_before_approval_test.go | Covered |
| approval-gate (#94/#131 cases inside model-result-hooks, hitl, etc.) | approval_gate_regressions_test.go, approval_gate_mutation_test.go | Covered |
| duplicate-tool-names | duplicate_tool_names_test.go | Covered |
| hooks-contract-fixes (#160), model-result-hooks (#179), hooks-session-lifecycle, hooks-post-model-call | hooks_parsed_input_test.go, model_result_hooks_test.go, interruption_test.go | Covered. The request-stripping and late-close cases are N/A in typed Go. |
| hitl-tool (#180 and #91 additions) | hitl_output_validation_test.go, tool_executor_test.go | Covered |
| tool-choice-relaxation | tool_choice_relaxation_test.go, interruption_test.go | 9 of 11 cases; dynamic re-arm missing (W2) |
| next-turn-params, next-turn-tool-choice-loop | next_turn_params_test.go | Covered |
| to-model-output-parity | to_model_output_parity_test.go | Covered |
| async-tool-background / -deferred / -registry | async_tool_*_test.go | Mostly covered; 4 deferred edge cases missing (W2) |
| tool-cancellation, run-cancellation | tool_cancellation_test.go, run_cancellation_test.go, tool_concurrency_test.go | Covered except the background-resume and MCP cases (W1, W2) |
| steering, task-tool-actions/-integration, tool-check, agent-tool | steering_test.go, task_tool_test.go, tool_task_test.go, tool_check_test.go, agent_tool_test.go | Covered |
| doom-loop, -fanout, -integration, -public-api, -escalation, -remediation | doom_loop_test.go, doom_loop_integration_test.go | Engine, vectors, fan-out and integration covered; escalation and remediation partial (W2) |
| get-usage | get_usage_test.go | Covered |
| tool-set, call-model-active-tools | tool_set_test.go, call_model_active_tools_test.go | Covered |
| reusable-stream, replay-buffer-compaction, tool-event-broadcaster | reusable_stream_test.go | Covered at unit level |
| model-result-replay-compaction | — | Not covered at `CallModel` level (W2) |
| tool-orchestrator | tool_orchestrator_test.go | Single-round subset only (W3) |
| server-tool, manual-tool-wire-schema | server_tool_test.go, strict_and_wire_schema_test.go | Covered |
| shared-context, tool-context | tool_context_schema_test.go | Covered. The signal cases map to `ctx` (Divergence #1). |
| stop-conditions | stop_conditions_test.go | Covered except rejection propagation |
| tool-name-events | — | `Name` not asserted on the HITL and rejected events (W2) |
| chat-compat (src), claude-type-guards | compat_test.go | Covered |
| final-response-validation, tool-terminal-empty-final | final_response_retry_test.go | Covered within the documented no-hard-error divergence |
| openrouter, user-agent | middleware_test.go | Covered. The Go module-path token is Divergence #7. |
| mcp/* | — | Out of scope (W1) |
| startup-import-closure, package-boundaries, *.test-d.ts | — | No Go analog (documented) |

---

## Divergences

**Documented (acceptable):**

- MCP subpath not ported (W1).
- "Parsed input" is decode-and-re-encode, the analog of Zod parsing.
- Output strip only applies with `additionalProperties: false` (W4).
- A ladder threshold of `0` disables a rung.
- `ToolCallsStream` omits the calls of non-completed responses.
- `DefaultMaxTurns` cap when `StopWhen` is absent.
- Pauses work without a `StateAccessor`.
- Set versus Merge context semantics.
- `StepResult.FinishReason` is filled in loop steps.
- Lowercase error strings.
- Server-tool fingerprints use snake_case keys.
- Getters honor `ctx`.
- No hard empty-final error.
- Typed hook payloads.
- Contract divergences #1–#7.

**Undocumented (warnings, all pre-existing):**

- Mixed-case `ConversationState` JSON keys (W3).
- `ExecuteToolLoop` is single-round (W3).
- Only `Model` and `Instructions` can be dynamic params (W3).

**Version honesty:** `upstreamer-changelog.md` records the port as
`@openrouter/agent@1.3.2`. The surface matches the CHANGELOG 0.9.0–1.3.2
checklist, minus the documented MCP subpath. `state.yaml` was not
self-advanced.

**Repo-owned files:** `.github/`, `LICENSE`, `scripts/upstream`, `go.mod` and
`go.sum` are untouched. The coverage floor was raised, not lowered.
`README.md` was edited, which is allowed. The go-sdk pin did not block
anything.

**New naming mappings:** the changelog's mapping table lists `ResumeToolResults`,
`NewAgentTool`, `Usage`, `DoomLoopVerdict`, `CreateToolSet`, `ActiveTools`,
`DoomLoop`, `ToolTimeout`, `ToolConcurrency`, `AsyncTools`, `StreamReplay`,
`ConversationStatusAwaitingAsyncTools`, `MarkMcpOptions`, and
`McpToolAnnotations`. The contract's Naming Map should adopt them.

---

## Recommendation

`state.yaml` can advance to `1a07d67`. Before or with the next sync:

1. Amend the contract's Scope to state explicitly whether
   `packages/agent/src/mcp/` is in or out of scope (W1).
2. Port the W2 edge-case tests. The highest value are:
   - background-tool approval-resume timeout (#178);
   - `.resolve()` with a coexisting `awaiting_approval` status, and with
     orphaned tasks;
   - tool-choice re-arm through `NextTurnParams`;
   - one `CallModel`-level `StreamReplayActiveConsumers` test.
3. Document the three W3 divergences in `upstreamer-changelog.md`, or converge
   them.
4. Document that `additionalProperties: false` is required for #180-style
   output stripping (W4).
5. Make `verify.sh` immune to a `TMPDIR` inside the repo (W5).
