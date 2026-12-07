FAIL

# Port Parity Eval — go-agent vs `@openrouter/agent` 1.3.1

- Delta: `680bceb` (@openrouter/agent 0.8.0) → `b195a8b` (@openrouter/agent 1.3.1), 78 upstream commits.
  `packages/agent/src`: 59 files, about +16.6k/−0.9k lines. Tests: 80 files, about +31.8k lines.
- What I graded: the whole working tree, including uncommitted edits and the untracked `*_test.go` files. I read the code directly. I did not rely on the earlier report, the changelog, or the run log.
- Commands run: `go test ./...` ok. `go test -race ./...` ok. `.upstreamer/scripts/verify.sh` reports `=== PASS: 0 failures ===`: coverage 74.9% against a floor of 74.5% (the floor went up from 72.0, not down), the go-sdk pin is v0.5.4, and the `service_tier` workaround is still in place. verify.sh's advisory test-parity check flags four upstream test clusters with no Go counterpart: `doom-*`, `shared-*`, `startup-*`, `steering-*`.
- Version honesty: `upstreamer-changelog.md` says plainly that this is a "partial sync toward 1.3.1 … **not** full 1.3.1 parity" and lists what was not ported. The changelog is honest. The problem is the verdict: PASS or PASS WITH WARNINGS would move `.upstreamer/state.yaml` to `b195a8b`. The next sync would then diff from 1.3.1 and skip every feature listed below. Under eval.md's rules ("a behavior that changed in this delta landed with no test", "parity gap in the load-bearing loop / state / hooks") this is a FAIL.

## Blocking findings

1. **Doom-loop detection is missing entirely** (upstream #73, #89; `lib/doom-loop.ts`, 1708 lines, plus about 600 lines wired into `model-result.ts`).
   - `CallModelInput` has no `DoomLoop` option.
   - There is no `DoomLoopMonitor`, ladder (observe/steer/escalate/block/stop), escalation, text-repetition detector, fingerprinting, or loopKey support.
   - `hooks_schemas.go`:
     - `HookName` has 9 names; upstream has 10 with `DoomLoopDetected`.
     - `IsBuiltInHookName("DoomLoopDetected")` is false.
     - There is no `DoomLoopDetectedPayload`/`Result` type.
     - `SessionEndReason` has no `doom_loop`.
   - `tool_types.go` `ConversationState` has no `DoomLoop` field.
   - No Go test covers any of it, against six upstream files: `doom-loop*.test.ts`, about 6.7k lines.
   - The feature is opt-in upstream, but it is a headline 0.9.x feature in the tool loop and the hooks. It also changes state shape.
2. **Async / background / deferred tools, the `task` tool, steering, and `tool.agent()` are missing** (#90; `async-tool-registry.ts`, `tool-task.ts`, `tool-check.ts`, `agent-tool.ts`, `inner-loop/resume-tool-results.ts`, `async-tools.ts`).
   - There is no `tool.background`/`tool.deferred`, `AsyncToolRegistry`, `ToolTask`, `TASK_TOOL_NAME`, check-in/steer inbox, `AgentTranscriptSource`, or `resumeToolResults` / `ToolTaskAlreadySettledError`.
   - `ConversationStatus` has no `awaiting_async_tools`.
   - `ConversationState` has no `PendingAsyncTools` / `SettledAsyncCallIds`.
   - Consequence: a v1 state blob written by TS 1.3.1 with these additive fields deserializes in Go and then silently loses them on re-serialize.
   - Upstream tests with no Go counterpart: `async-tool-*.test.ts`, `task-tool-actions`, `task-tool-integration`, `steering`, `agent-tool`.
3. **Tool timeouts, cancellation, and concurrency are missing** (#90, #178).
   - `CallModelInput` has no `ToolTimeoutMs` or `ToolConcurrency`, and tools have no per-tool `TimeoutMs`.
   - There is no `Semaphore`/`acquireAll`.
   - `executeToolCallsForTurn` (model_result.go:1254) runs calls one after another, with no deadline or in-flight abort set.
   - #178 explicitly extends timeout and abort enforcement to the approval-resume path (`executeToolForUnsentResult` → `raceToolDeadline`). Go's `prepareResumeRequest` has nothing equivalent.
   - Untested: `tool-cancellation.test.ts`, `run-cancellation.test.ts`.
4. **The tool-set helper (`createToolSet`, #31, `tool-set.ts` / `tool-set-types.ts`, about 1.4k lines) is missing.** Only the `ActiveTools` filter was ported. `tool-set.test.ts` (1585 lines) has no counterpart.
5. **`streamReplay` compaction is missing** (#109, #116). Go's `ReusableStream` is always full-replay. Full replay is upstream's default, so default behavior matches. But the opt-in `StreamReplay: "active-consumers"` option and #116's backlog release and waiter-wake fixes have no port and no tests (`replay-buffer-compaction`, `model-result-replay-compaction`, `reusable-stream`, `tool-event-broadcaster` deltas).
6. **MCP needs a contract decision before state can advance.**
   - My reading: the contract scopes out `packages/mcp/` (`@openrouter/mcp`). At the target, upstream moved MCP into `packages/agent/src/mcp/` and ships it as the `@openrouter/agent/mcp` subpath: `createMCPTools`, cache/rehydrate, elicitation, annotations (#148), MCP wire schema (#146), MCP timeouts (#178).
   - Read literally ("Port only `packages/agent/`"), that is in scope. The contract's intent ("adding it is a deliberate contract change") says a sync must not start porting it unasked.
   - I do not count MCP as a separate blocker. But either it is ported or `upstreamer.md` is amended to exclude `packages/agent/src/mcp`. Until one happens, advancing to `b195a8b` would be an implicit decision nobody made.
   - Go does keep `IsMcpTool`/MCP branding from the baseline.

## Warnings (not blocking alone)

- **W1. Stale `PendingToolCalls` after a client-tools resume** (model_result.go has no clear path).
  - After an `awaiting_client_tools` pause, resuming with the `function_call_output` finishes with `Status=complete`, but `State().PendingToolCalls` and `PendingToolCalls(ctx)` still return the old call. I confirmed this with a probe.
  - Upstream clears `pendingToolCalls` once the resumed request gets a response (`resumingFromClientTools` → `clearOptionalStateProperties(['pendingToolCalls'])`).
  - This gap already existed at the baseline and is not part of this delta, but it is a state-parity bug. The same leftover after an `awaiting_hitl` resume via output matches upstream, which does not clear it there either.
- **W2. A HITL sibling of an approval-gated call gets lost.**
  - In a turn with an approval-required call and a HITL call that pauses, `executeAutoApproveTool` returns nil for the HITL call. On approval, the resume request carries its `function_call` with no output.
  - I confirmed this with a probe. It matches upstream exactly (`executeToolForUnsentResult` returns `null` and `executeAutoApproveTools` drops it), so it is not a port divergence. It should be reported upstream.
- **W3. Several delta behaviors are covered only on one path.**
  - `TestExecutedCallIsThreadedIntoTurnContext` (#91) covers only `Execute`. Upstream's `hitl-tool.test.ts` covers `onToolCalled`, and also pins that `onResponseReceived` gets no synthesized call.
  - `shared-context`, `turn-context`, `tool-name-events`, `hooks-post-model-call`, and the `model-result-hooks` additions (+468 lines) have no clear one-to-one Go cases.
- **W4. Documented compatibility notes, acceptable:**
  - #161 does not apply because Go tool context has no schema.
  - `NextTurnParams` run in sorted key order rather than declaration order.
  - Go has no function-valued `ToolChoice` to re-arm.
  - These are recorded in the changelog's compatibility notes, not in the contract's Idiomatic Divergences list. They should be promoted into the contract on the next contract edit.
- **W5. New upstream symbols need naming-map entries once ported:** `doomLoop`, `toolTimeoutMs`, `toolConcurrency`, `streamReplay`, `createToolSet`, `resumeToolResults`, `tool.background` / `tool.deferred` / `tool.agent`. Mappings already derived in this tree:

  | TypeScript | Go |
  | --- | --- |
  | `getUsage()` | `Usage(ctx)` |
  | `activeTools` | `ActiveTools` |
  | `strict` | `ToolConfig.Strict *bool` |
  | `wireInputSchema` | `WireInputSchema` |
  | `nextTurnParams` | `NextTurnParams` |
  | `toModelOutput` | `ToModelOutput` |
  | `findDuplicateClientToolName` / `assertUniqueClientToolNames` | `FindDuplicateClientToolName` / `AssertUniqueClientToolNames` |

## Verified correct (with covering Go tests)

**The HITL mid-round fix.** I re-checked `executeToolCallsForTurn` (model_result.go:1254–1350):
- A call returning `ErrHITLPause` is collected and the loop continues.
- Every later call runs, and its output is appended to `state.Messages` as it is produced.
- Only after the whole round does the status become `awaiting_hitl`, with just the paused calls pending. HITL takes precedence over unresolved manual calls, as in upstream's `persistHitlPause`.
- No follow-up is sent while paused (`isPausedStatus` break).
- Test: `TestHITLPauseStillRunsTheRestOfTheRound`.
- My probe (`[regular, HITL, regular]` with no StateAccessor, then a resume with an output for the HITL call) confirmed:
  - both regular tools ran exactly once and were not re-run;
  - the resume request pairs each `function_call` with exactly one output, and every `function_call` comes before its output.

**Approval gate, probed.**
- Turn with `[RequireApproval call, auto call]`:
  - the auto tool runs before the pause, and the gated one waits;
  - state survives `Serialize` → `Deserialize`;
  - approving runs the gated tool once and the auto tool is not re-run;
  - the resume request order is `function_call` → `function_call_output` for both calls;
  - final state is `complete`, with pending and unsent cleared.
- Tests: `TestMixedApprovalExecutesAutoToolsBeforePausing`, `TestMixedApprovalRejectStillSendsAutoOutput`, `TestMixedRegularHITLPreservesRegularOutput`, `TestApprovalResumeReplaysFunctionCallBeforeOutput`, `TestConversationStatePersistsFunctionCallBeforeOutput`.

**Paused resume, probed (#131).**
- A resume with no decisions sends zero requests.
- `Text` and `TextStream` return `*ConversationPausedError` with `InputDropped=true`.
- `RequiresApproval` is still true.
- `state.Messages` is unchanged and `Save` is not called.
- Tests: `TestResumeWithoutDecisionsStaysPaused`, `TestHITLResumeWithOutputForPendingCallProceeds`, `TestPausedResumeKeepsPausedWhenInputDoesNotReleaseIt`, `TestPartialDecisionsReportThePause`, `TestEveryResponseAndStreamGetterReportsThePause`, `TestPauseErrorCapsListedIDsAndOmitsInputNote`, `TestDuplicatedApprovalDecisionExecutesOnce`, `TestDuplicatedRejectionRecordedOnce`, `TestConflictingApprovalDecisionRefusedBeforeAnythingRuns`, `TestStateAccessorPersistsWhenResumeRepauses`.
- A fresh HITL pause (not a resume) returns `""` with a nil error from `Text`. That matches upstream, where `finalResponse` is set.

**NextTurnParams, probed (#114, #153).**
- In one round, a failing tool's `temperature` param was not applied; a succeeding tool's `model` param was applied to request 2.
- Tests: `TestNextTurnParamsToolChoiceReachesTheFollowUpRequest`, `TestNextTurnParamsAbsentLeavesToolChoiceAlone`, `TestNextTurnParamsOnlyRunForSuccessfulCalls` (PreToolUse block / invalid args / execute error), `TestNextTurnParamsReceiveThePreToolUseMutatedInput`, `TestNextTurnParamsComposeAndSetRequestParameters`, `TestApplyNextTurnParamsToRequestTypesAndClearing`.
- Like upstream, the approval-resume path does not apply NextTurnParams.

**Smaller fixes:**

| Fix | Covering Go tests |
| --- | --- |
| #91 | `TestExecutedCallIsThreadedIntoTurnContext` (Execute path only; see W3) |
| #93 (`FromChatMessages` emits `function_call` items, completed status, no empty assistant message) | `TestFromChatMessagesEmitsFunctionCallItems`, `TestChatRoundTripEveryRole`, `TestToChatMessageFeedsBackThroughFromChatMessages` |
| #94 (gate on the final-response path; predicates get parsed args, fail closed) | `TestAllowFinalResponsePathEnforcesApprovalGate`, `TestAllowFinalResponsePathHonorsPermissionDeny`, `TestApprovalPredicateReceivesParsedArguments`, `TestApprovalPredicateFailsClosedOnSchemaInvalidArguments`, `TestCallLevelApprovalCheckSeesParsedOrRawArguments` |
| #97 | `TestUsageSumsEveryRoundWithoutHooks`, `TestUsageCountsUsagelessResponsesAndOmitsCost`, `TestUsageReturnsZeroedTotalsWhenTheRunFails`, `TestUsageAgreesWithSessionEndTotals`, `TestUsageReportsOnlyCallsBeforeAnApprovalPause` |
| #99 | `TestStrictIsPassedThroughToTheWireDefinition` |
| #100 | `TestForcedToolChoiceRelaxesAfterToolRound`, `TestForcedFinalTurnStillUsesToolChoiceNone`, `TestForcedToolChoiceSatisfactionPersistsAcrossApprovalResume`, `TestForcedToolChoiceIsNotConsumedWithoutAToolCall`, `TestForcedToolChoiceRelaxesFirstRequestAfterClientToolResume` |
| #110 | `TestToolExecutionValidationAndGeneratorEvents` (`Events == nil`, live events still emitted) |
| #114 | NextTurnParams tests above |
| #118 / #146 | `TestWireInputSchemaIsSentVerbatimAndSanitized`, `TestWireInputSchemaDoesNotReplaceValidation`, `TestDerivedSchemaUsedWithoutWireInputSchema` |
| #125 / #177 | `TestTruncatedResponseFinalizesWithoutExecutingOrRequestingAgain`, `TestNonCompletedStatusesNeverExecuteTools`, `TestStreamingResponseIncompleteEventIsTerminalAndNotExecuted`, `TestStreamingCompletedEventWithNonCompletedStatusIsNotExecuted`, `TestStreamingResponseFailedEventSurfacesError`, `TestFollowUpTurnWithNonCompletedStatusStopsEvenWhenStopWhenFires`, `TestExtractorsReturnToolCallsOnlyForCompletedResponses` |
| #131 | paused-resume tests above |
| #143 | `TestStopWhenMetSkipsAutoSiblingsOfApprovalGatedCall` |
| #153 | `TestNextTurnParamsOnlyRunForSuccessfulCalls` |
| #155 | `TestToModelOutputReceivesParsedInputAndShapesTheModelOutput`, `TestToModelOutputRunsOnTheApprovalResumePath`, `TestUnsentContentArraysSurviveAStateRoundTrip` |
| #160 | `TestAbortedBlockingHookChainFailsClosed` |
| #161 | documented as not applicable (W4) |
| #162 | `TestDuplicateClientToolNamesRejected`, `TestDuplicateNameAddedBeforeResumeCannotReceiveApprovedCall` (the check runs after the ActiveTools filter, like upstream) |
| #179 | `TestLifecycleHooksSeeParsedToolInput`, `TestPermissionRequestSeesParsedToolInput`, `TestPreToolUseCanRepairSchemaInvalidInput`, `TestPreToolUseInvalidMutationIsBlocked`, `TestPreToolUseMutationCannotBypassApproval`, `TestSchemaInvalidArgumentsAreGatedBeforePreToolUse`, `TestUnconditionalApprovalAppliesPreToolUseOnceOnResume`, `TestUserPromptSubmitSeesStructuredUserMessage`, `TestUserPromptSubmitMutationAppendsTextWhenNoneExisted` |
| activeTools | `TestActiveToolsFiltersSentAndExecutableTools`; probe: `ActiveTools: []` omits the `tools` key, matching upstream's collapse to undefined |
| User agent (#120) | `TestMiddlewareClientAppendsAgentUserAgent`, `TestNewOpenRouterSendsAgentUserAgentOnTheWire` (Go module token, per Divergence 7) |

**Baseline guarantees still hold:**
- Stream errors reach every consumer: `TestSDKStreamErrorPropagatesToConsumers`, `TestReusableStreamSubscriberReceivesCompletionError`, `TestStreamEndingWithoutCompletedEventErrors`.
- State versioning: the `TestConversationStateSerialization*` tests.
- Hooks session threading and drain: `TestHooksManagerSessionIDThreading`, `TestHooksManagerAsyncDrain`, `TestHooksSessionAndPostModelCallLifecycle`.

**Repo-owned files are intact:** `.github/`, `LICENSE`, `scripts/upstream`, and the coverage floor (raised, not lowered).

## Recommended next actions

1. Do **not** advance `state.yaml`. Either:
   - (a) port the missing 0.9.0–1.3.1 features: doom-loop with the `DoomLoopDetected` hook, `doom_loop` SessionEnd reason, and `ConversationState.DoomLoop`; async/background/deferred tools, the task tool, steering, `tool.agent`, `ResumeToolResults`, and `awaiting_async_tools`; tool timeouts and concurrency; `CreateToolSet`; and `StreamReplay` with #109/#116 semantics. Port upstream's test cases for each. Or:
   - (b) amend the contract to scope out specific features and record each as a deliberate divergence. That is a contract change, not a sync decision.
2. Decide MCP scope in `upstreamer.md`, since `packages/agent/src/mcp` is now part of `@openrouter/agent`.
3. Even before full parity, keep unknown additive v1 `ConversationState` fields (`doomLoop`, `pendingAsyncTools`, `settledAsyncCallIds`) when deserializing, and accept or reject the `awaiting_async_tools` status explicitly, so a cross-language state blob is not silently stripped.
4. Fix W1: clear `PendingToolCalls` when a client-tools resume gets a response. Add the upstream `manual-tool-pending-state` case.
5. Extend the #91 coverage to the `OnToolCalled` and resume paths.

---

# Bankruptcy declaration (converter)

The eval result above is **FAIL**. `.upstreamer/state.yaml` was **not**
advanced; it still names `680bceb4598f228d3e2ec58e2416e4335cdff059`
(`@openrouter/agent` 0.8.0). The next run will retry the same
`680bceb..b195a8b` delta. The ported work in the working tree stays as an
honest partial sync, and `upstreamer-changelog.md` labels it as one.

## Eval rounds and fix attempts

1. **Eval 1 — FAIL.** Blockers: doom-loop detection, async tools (plus
   timeouts and concurrency), tool-set, version honesty, and the missing
   `NextTurnParams`/`ToModelOutput` integration.
   **Fix attempt 1:**
   - ported tool-level `NextTurnParams` (all nine keys, only for calls that
     ran successfully, composed across tools, toolChoice kept as the
     configured policy) and `ToModelOutput` (on every result path, including
     approval resume, with content arrays passed through);
   - fixed the `FromChatMessages` #93 empty-assistant case and set
     `status: completed` on its function-call items;
   - added a client-tool-resume tool-choice test and raised the coverage
     floor.
2. **Eval 2 — FAIL.** The same large-feature blockers, plus a new
   load-bearing bug found by the evaluator's probe: a HITL pause dropped the
   rest of its round (this bug predates this run).
   **Fix attempt 2:**
   - a HITL pause now lets the rest of the round run and saves those outputs
     before pausing, with only the HITL calls pending
     (`TestHITLPauseStillRunsTheRestOfTheRound`);
   - unset `strict` is now sent as `null`, matching upstream.
3. **Eval 3 (the report above) — FAIL.** It confirmed both fixes. The only
   remaining blockers are large upstream features that are absent.
   **Follow-up for its warning:** a client-tools resume now clears stale
   pending calls (`TestClientToolsResumeClearsStalePendingCalls`). This didn't
   affect the verdict, so no further eval was run.

## Why no coherent fix exists inside this run

None of the remaining blockers is a focused fix. Each is a whole subsystem:

- **Doom-loop detection:** `lib/doom-loop.ts` (about 1.7k lines), about 600
  lines of loop wiring, and about 6.7k lines of tests, plus the cross-port
  RFC 8785 / SHA-256 fingerprint vectors.
- **Async tool lifecycles:** registry, task tool, steering, agent tools,
  `resumeToolResults`, timeouts and concurrency — thousands of lines.
- **Tool-set:** about 1.4k lines.
- **MCP:** needs a contract decision first.
- **`streamReplay` compaction.**

Porting them is out of proportion to a single sync, and the `go-sdk` pin was
not the blocker. Advancing state now would let the next sync diff from 1.3.1
and skip all of it.

## Recommended human action

1. **Review the partial port.** This PR's partial port is mergeable on its
   own: it is verified, every behavior has a test, and the changelog is
   honest. Merge it with `state.yaml` left at `680bceb`. Do **not** hand-edit
   `state.yaml`.
2. **Decide scope in `.upstreamer/upstreamer.md`.** Either:
   - keep MCP out (upstream now ships it as `packages/agent/src/mcp`, the
     `@openrouter/agent/mcp` subpath) by stating that explicitly, and say
     whether doom-loop, async tools, tool-set and `streamReplay` are required
     parity or deferred; or
   - schedule dedicated port runs for each subsystem — doom-loop first, since
     it changes the hook set and `ConversationState`.

   Upstream ships doom-loop conformance vectors meant for the Go port
   (`tests/vectors/doom-loop-fingerprints.json`).
3. **Add a state-preservation decision for TS-written blobs.** Until async
   tools are ported, `ConversationState` silently drops
   `pendingAsyncTools` / `settledAsyncCallIds` / `doomLoop` on re-serialize.
   Either add pass-through fields or document it.
4. **Add the new naming mappings to the contract table:**

   | TypeScript | Go |
   | --- | --- |
   | `getUsage` | `Usage(ctx)` |
   | `activeTools` | `ActiveTools` |
   | `strict` | `Strict *bool` |
   | `wireInputSchema` | `WireInputSchema` |
   | `nextTurnParams` | `NextTurnParams` + `NextTurnParam*` keys |
   | `toModelOutput` | `ToModelOutput` |
   | `preToolUseApplied` | `PreToolUseApplied` |
   | `consumedForcedToolChoiceKey` | `ConsumedForcedToolChoiceKey` |
   | `findDuplicateClientToolName` / `assertUniqueClientToolNames` | `FindDuplicateClientToolName` / `AssertUniqueClientToolNames` |
   | `responseHasToolCalls` | `ResponseHasToolCalls` |
   | paused-getter error | `ConversationPausedError` |
   | duplicate-name / conflict errors | `ErrDuplicateToolName` / `ErrConflictingApprovalDecision` |

5. **Record the documented divergences in the contract's Idiomatic
   Divergences:**
   - `NextTurnParams` run in sorted key order;
   - Go has no function-valued `ToolChoice`;
   - #161 does not apply (no context schemas).
