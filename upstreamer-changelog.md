# go-agent Changelog

## Async Tools, Doom-Loop Detection, Tool Sets, And 1.3.2 Parity (ported from `@openrouter/agent@1.3.2`)

### New features

- **Async tools.** `ToolConfig.Run` with `Lifecycle` (`ToolLifecycleSync` default, `ToolLifecycleBackground`, `ToolLifecycleDeferred`) is the unified tool kind:
  - Background tools that settle inside `Grace` (default 250ms) behave like sync tools. Otherwise the model gets a pending placeholder, the loop keeps going, and the result is injected as a `tool_task_result` user message at the next safe turn boundary.
  - `AsyncToolsConfig.OnRunEnd` (`drain` default / `detach` / `cancel`) decides what happens to tasks still running when the run ends.
  - Deferred tools return `rc.Defer(taskID)` and pause the run with the new `ConversationStatusAwaitingAsyncTools`. Settle them with `TypedTool.Resolve` / `Fail` / `Cancel` or `ResumeToolResults`, from any process holding the `StateAccessor`.
  - Settlement is at-most-once (`*ToolTaskAlreadySettledError`). It is bound to the owning tool's schema fingerprint, so a same-named tool with a looser output schema cannot settle another tool's task.
- **Universal `task` tool.** When a long-running tool is registered, one `task` tool is appended. The model uses it to check (status / logs / transcript), steer, fetch the result of, or cancel a task. Tools can provide a custom `Check` handler. `"task"` is now a reserved tool name.
- **Async task control in code.**
  - `ToolRunContext.Log` and `OnMessage`.
  - `ModelResult.AsyncTasks`, `CancelTask`, `SendToTask`, `QueueUserMessage`.
  - `tool.async_started` / `tool.async_settled` events.
- **`NewAgentTool`.** A subagent tool whose work is a child `CallModel` run, delivered as a background task with a live transcript and steering.
- **Tool timeouts and concurrency.** `ToolConfig.Timeout` / `CallModelInput.ToolTimeout` give the model a `{error, code: tool_timeout}`-style output and cancel the tool's context. `ToolConfig.MaxConcurrency` and `CallModelInput.ToolConcurrency` bound parallel execution. `ModelResult.Cancel` now also cancels in-flight tool work. `CallModelInput.RequestTimeout` bounds each model request.
- **Doom-loop detection.** Set `CallModelInput.DoomLoop` to `true` or a `DoomLoopConfig`.
  - It detects repeated identical tool calls (including repeated parallel fan-outs), repeated server-tool calls, and repeated text.
  - It responds with a graduated ladder: observe → steer → escalate (stronger model and/or advisor consult) → block → stop.
  - Use `ToolConfig.LoopKey` to define call identity, the new `DoomLoopDetected` hook to observe or override actions, and `ModelResult.DoomLoopVerdict` to read the verdict.
  - Detector state persists in `ConversationState.DoomLoop`. A run halted this way ends with `SessionEndReasonDoomLoop`.
  - The engine (`DoomLoopMonitor`, fingerprints) is exported and matches the cross-port conformance vectors.
- **Tool sets.** `CreateToolSet` adds declarative activate / deactivate / conditional activation and situations. `CallModelInput.ActiveTools` limits which tools are sent and executable.
- **`ModelResult.Usage`.** Aggregate token/cost usage across every model call of a run, with or without hooks.
- **`NextTurnParams` is now wired into the loop.**
  - A tool can change the next request's `model`, `instructions`, `temperature`, `toolChoice`, and more. `toolChoice` lets a tool-search tool widen an `allowed_tools` choice without touching `tools`.
  - It runs only for calls whose tool body ran without error, with the input the tool actually ran on.
- **New `ToolConfig` options.**
  - `ToModelOutput` maps outputs to content items. It receives the decoded input and also applies on the approval-resume path.
  - `Strict` is sent on the wire.
  - `WireInputSchema` sends a caller-owned schema verbatim.
  - `ContextSchema` (plus `CallModelInput.SharedContextSchema`) validates context writes. Context setters now return an error and leave the stored context unchanged on failure.
- **MCP integration support.** `MarkMcp` accepts `MarkMcpOptions` (loop key, `McpToolAnnotations`, wire schema). `McpAnnotationsOf` reads the annotations back.
- **Stream replay.** `CallModelInput.StreamReplay` (`StreamReplayActiveConsumers`) lets result streams drop history that every attached consumer has already received.
- **Server tool ids.** `ServerToolConfig.ID` is a stable tool-set identity, defaulting to `server:<type>`.

### Behavior changes and fixes

- **Non-completed responses never run tools.** A response that is not `completed` — for example truncated at `max_output_tokens` (`incomplete`) — never executes its tool calls; the run finishes with that response. Streams now end on `response.incomplete`, and a `response.failed` event surfaces as an error.
- **Approval hardening.**
  - `ApproveToolCalls` / `RejectToolCalls` are de-duplicated.
  - An id that appears in both lists, or decisions passed without state, makes `CallModel` return an error.
  - Resuming a paused conversation without a decision now stays paused: no request is sent, and the supplied input is neither sent nor saved. `Response` / `Text` / `ToolCalls` and the streams then return an error naming the pause and the pending call ids.
- **Approval-gate fixes.**
  - The forced-final-response path now applies the approval gate, so it no longer runs approval-required tools unguarded.
  - Approval predicates and lifecycle hooks see arguments decoded through the tool's input type. Undecodable arguments fail closed, so approval is required.
  - Each call is gated once per response, and a `PreToolUse` mutation is re-gated.
  - When a stop condition is already met and `AllowFinalResponse` is `false`, auto-approved siblings of a gated call are recorded as skipped instead of executed.
- **Forced `tool_choice` relaxes to `auto`.** A forced choice (`required`, a specific tool, or `allowed_tools` with mode `required`) relaxes to `auto` after it produces a tool call, including across pauses, so the model can give a final text answer.
- **Hooks.** A blocking hook chain (`PreToolUse`, `UserPromptSubmit`) that is aborted part-way now reports blocked (fails closed). `UserPromptSubmit` also handles structured (content-array) user messages.
- **HITL outputs are validated before reaching the model.** They are checked against the output schema, and properties the schema closes off (`additionalProperties: false`) are stripped.
- **Duplicate names rejected.** Two client tools with the same name are now rejected by `CallModel`.
- **Generator yields are no longer collected** on `ToolExecutionResult.Events`; they are still streamed live.
- **Interruption via state.** The loop now checks the `StateAccessor` for `InterruptedBy` at the top of each iteration. When it is set, the run stops, is saved as `ConversationStatusInterrupted` with a `PartialResponse` (text and tool calls), and ends with `SessionEndReasonUser`.
- **One failing call no longer fails the run.** A call whose execution fails outright now becomes that call's error output, and the round continues.
- **`ExecuteToolLoop` changes.** It refuses background/deferred tools before running their body, and it now skips manual tools and HITL calls that pause instead of returning results for them.
- **Stop-condition steps changed.** `StopWhen` conditions now count **executed tool rounds** (as upstream does), so `StepCountIs(1)` stops after the first tool round, not after the first response. To stop on the first tool-call response, use `StepCountIs(0)`.
- **Parallel tool calls.** Tool calls within one round now run in parallel (bounded by `ToolConcurrency`); outputs keep call order. Every HITL call in the round runs before the round pauses.
- **Function tool `strict`.** The flag is now `null` (provider default) unless `ToolConfig.Strict` is set. It was previously always `true`.
- **Flat tool schemas.** Schemas generated from Go structs are now flat (no root `$ref`/`$defs`), and validation follows local `$ref`s and checks `enum`/`const`. Previously, struct-derived schemas skipped field rules such as `required`.
- **Invalid-JSON arguments are answered, not dropped.** A call with invalid JSON arguments now gets a parse-error output instead of being dropped.
- **User input is persisted.** The caller's input for a turn is now saved to conversation state together with the first response, so resumed conversations keep the user prompt. State is also saved after every response and tool round, not only at pauses and completion.
- **Executed call in `TurnContext`.** `ToolExecuteContext.Turn.ToolCall` now carries the executed call, and `ToolExecuteContext` gains `CallID` / `ConversationID`.
- **Request IDs on tool outputs.** Tool outputs sent to the model carry the id `output_<callId>`.
- **Chat compatibility.** `FromChatMessages` turns assistant `ToolCalls` into `function_call` items after the message, and drops an empty assistant message only when tool calls replace it. `IsClaudeStyleMessages` is now a structural check.

### Compatibility notes

- MCP support (`@openrouter/agent/mcp`, `createMCPTools`) is not ported: it needs an MCP client the Go substrate does not have. Only the tool-level MCP markers (`MarkMcp`, `MarkMcpOptions`, `McpToolAnnotations`) are available to integrations.
- "Parsed input" (what hooks, predicates, `ToModelOutput`, and `NextTurnParams` receive) is the Go analog of Zod parsing: the arguments are decoded into the tool's input type and re-encoded. Zod defaults and transforms have no counterpart beyond what the type's JSON decoding does.
- Output-schema stripping applies only to object schemas with `additionalProperties: false`. Go's JSON-Schema validator does not reject extra keys, so this is the closest equivalent of Zod's strip behavior.
- In `DoomLoopLadder`, a threshold of `0` disables a rung (upstream uses `false`).
- `ToolCallsStream` does not report the tool calls of a non-completed response. Upstream's stream view still reports them as they arrive.
- With no `StopWhen`, go-agent still caps a run at `DefaultMaxTurns` executed rounds (or `MaxTurns`); upstream runs until the model stops calling tools.
- Approval, HITL, and client-tool pauses work without a `StateAccessor`, using `ModelResult.State()` and `CallModelInput.State`. Upstream requires an accessor to pause for approval.
- `SetContext` / `SetSharedContext` replace the entry and `MergeContext` / `MergeSharedContext` merge it. Writes are validated only when a schema is declared; without one they are stored, whereas upstream ignores them.
- `StepResult.FinishReason` is filled with the response status (e.g. `completed`) for each executed round, so `FinishReasonIs` can match inside the loop; upstream leaves `finishReason` unset on loop steps.
- Error strings follow Go's lowercase convention, so a few texts differ in case or wording from upstream's (e.g. `stream ended without completion event`).
- Server-tool doom-loop identities are built from the item's JSON field names, which are snake_case in the Go SDK, so server-tool fingerprints are not comparable across ports. Client-tool fingerprints match the cross-port conformance vectors.
- Blocking getters (`Text`, `Response`, `State`, …) honor their `context.Context`: a cancelled context stops the wait, not the run. Use `Cancel` to stop the run.
- Serialized `ConversationState` uses Go field names at the top level (including the new `DoomLoop`, `PendingAsyncTools`, `SettledAsyncCallIDs`, `ConsumedForcedToolChoiceKey`), while nested entries such as `PendingAsyncTool` and the doom-loop state use upstream's camelCase keys. Go state blobs are not interchangeable with TypeScript ones.
- `ExecuteToolLoop` runs a single round of tool calls and does not call the model, whereas upstream's `executeToolLoop` is a multi-round loop. Use `CallModel` for the full loop.
- Only `ModelFunc` and `InstructionsFunc` can be resolved per turn. Upstream lets any request field be a function of the turn context.
- Tool-set error messages follow Go's lowercase error-string convention (`unknown tool: "x"`, `duplicate tool ID: "x"`), so they differ in case from upstream's.
- The `startup-import-closure` and `.test-d.ts` checks guard TypeScript module-load cost and conditional types; they have no Go equivalent.

## Unreleased

- Fixed a possible nil-pointer dereference in the `AllowFinalResponse` test path
  and lower-cased the `stop hook: …` wrapped error string to follow Go
  conventions (it was `Stop hook: …`). If you match on that error's text rather
  than using `errors.Is`/`errors.As`, update the comparison.
- No behavior changes to the public API. The rest of this release is test and CI
  hardening: the race detector, a coverage ratchet, and per-required-symbol
  coverage are now enforced gates, and `ToolEventBroadcaster` plus the
  `stream_guards.go` predicates are now used by the streaming loop instead of
  sitting alongside duplicate inline logic.

## Lifecycle Hooks, Versioned State, And 0.8.0 Parity (ported from `@openrouter/agent@0.8.0`)

- Added `HooksManager` (`NewHooksManager`), a typed lifecycle-hook system with the nine built-in hooks — `PreToolUse`, `PostToolUse`, `PostToolUseFailure`, `UserPromptSubmit`, `Stop`, `PermissionRequest`, `SessionStart`, `SessionEnd`, and `PostModelCall` — plus fully custom hooks via the generic `On`/`Emit` functions. Register built-ins with the typed `OnXxx`/`EmitXxx` methods (`manager.OnPreToolUse(...)`, etc.).
- `CallModelInput.Hooks` accepts a `*HooksManager` or an `InlineHookConfig` (via `ResolveHooks`) to install hooks on a run.
- `PreToolUse`/`PostToolUse`/`PostToolUseFailure` now fire around every client-tool execution path (auto-approve, manual approval, approved-on-resume) — a `PreToolUse` block synthesizes a rejected tool result without running the tool; a mutated input is used for the actual call.
- `PermissionRequest` now fires for every approval-gated tool call before the human-approval pause: `allow` promotes the call past the gate and executes it this round, `deny` synthesizes a rejected output without pausing or executing, and `ask_user` (the default, and the behavior with no hooks installed) falls through to the existing approval pause. Risk level (`low`/`medium`/`high`) is derived from the approval gate's shape, matching upstream.
- `Stop` now fires whenever a `StopWhen` condition halts the loop mid-tool-call: a handler's `ForceResume` keeps the run going instead of taking the forced-final-response turn, and `AppendPrompt` injects a user message (independently of `ForceResume`) into both the conversation state and the next request. Consecutive overrides without tool progress are capped (mirroring upstream's `MAX_FORCE_RESUME_OVERRIDES`) so a misbehaving handler can't spin the loop forever.
- `UserPromptSubmit` now fires once per run against the latest user-role text message in the accumulated input: a handler can mutate that message's content before the first request is sent, or reject the prompt outright (surfaced as a `CallModel` error before any model call is made).
- `PostModelCall` fires once per materialized model response (initial, resume, tool-round, final, and retry turns — including the `resume` tag for the model call issued right after processing an approval/HITL resume) with per-call usage (`ModelCallUsage`); `SessionStart`/`SessionEnd` fire once per *non-resuming* `CallModel` call, with `SessionEnd` carrying aggregated `SessionUsageTotals` across that call's model calls. An approval/HITL resume call (state `awaiting_approval`/`awaiting_hitl` plus `ApproveToolCalls`/`RejectToolCalls`) is treated as a continuation of the same logical session and does **not** get its own `SessionStart`/`SessionEnd` pair — only `PreToolUse`/`PostToolUse`/`PostModelCall`/`Stop`/`PermissionRequest` fire during it, matching upstream. Session identity is threaded per-emit (`EmitOptions.SessionID`), so one `HooksManager` is safe to share across concurrent `CallModel` runs.
- Hooks are drained (`HooksManager.Drain`) on every `CallModel` exit path, including a no-tools stream error before any tool ever runs, so fire-and-forget handler work set up via `AsyncResult`/`AsyncOutput` is never silently dropped.
- Added a versioned `ConversationState` serialization contract: `SerializeConversationState` / `DeserializeConversationState`, `ConversationStateVersion`, `*UnsupportedStateVersionError` for a future/incompatible version, and `*InvalidStateError` for malformed or incomplete state JSON. Version-less legacy blobs are accepted and normalized to version 1.
- Unresolved manual (client-executed) tool calls now pause a run with the distinct `ConversationStatusAwaitingClientTools` status (previously reported as the generic `interrupted` status), so callers can tell "you must execute this tool call yourself" apart from an arbitrary interruption or a HITL pause.
- `AllowFinalResponse` is now **default-on**: omitting it behaves like bare `true`. When a stop condition halts the loop mid-tool-call, go-agent executes the pending tool calls and issues one more request with `tool_choice: "none"` — keeping `tools` in the request (rather than stripping them) so the prompt-cache prefix survives — and appends `DefaultFinalResponseDirective` as a final user message so models that emit tool-call syntax as text don't leak an unparsed call into the answer. A non-empty string still overrides the wording; `""` forbids further tool calls without appending a message; `false` still disables the forced final turn entirely.
- Added `CallModelInput.StrictFinalResponse`. A completed run that ends with a genuinely empty response after at least one tool round is retried once (mirroring the model needing a one-turn nudge); `StrictFinalResponse: true` skips that retry.
- Added MCP-source discrimination: `MarkMcp(tool)` / `IsMcpTool(tool)`, and a `Source` field (`ToolSourceClient` / `ToolSourceMCP`) on `ToolExecutionResult` and `ToolStreamEvent`/`ToolResultEvent`, so a tool wrapped from a remote MCP server can be identified without changing its execution or wire shape.
- Added `ReusableStream[T].IsComplete()`, mirroring the source-exhausted flag on the underlying fan-out stream.
- Fixed a `CallModelInput.StateAccessor` persistence bug: an approval/HITL resume that itself left calls pending (not every decision resolved the round, so the resume re-paused) never saved the updated state back to the accessor. A caller relying solely on `StateAccessor.Load`/`Save` (rather than manually re-threading `ModelResult.State()`) could reload stale state on the next `CallModel` call and re-execute an already-approved tool. The resume path now saves before returning on that pause, matching the save that already happened at the end of a fully-resolved run.

## Initial Go Port

- Ported the OpenRouter agent toolkit to a standalone Go module with package name `agent` and module path `github.com/OpenRouterTeam/go-agent`.
- Added the core Responses API call path on top of the official OpenRouter Go SDK, including the `OpenRouter` wrapper and middleware-based request/response interception.
- Added regular, generator, manual, HITL, and server tool shapes with JSON Schema generation, schema sanitization, typed input decoding, and tool-event streaming.
- Added `ModelResult` consumers for final text, full response, text/reasoning streams, tool streams, tool-call streams, new-message streams, state, and cancellation.
- Added conversation state helpers, approval partitioning, stop conditions, tool context storage, reusable fan-out streams, and tool event broadcasting.
- Added approval/HITL resume support: pending calls can be approved or rejected, original `function_call` items are replayed before matching outputs, and `previous_response_id` is carried forward.
- Follow-up requests now preserve accumulated input/history, including the original user input, response output items, tool outputs, and carried `previous_response_id`.
- Added `AllowFinalResponse` behavior: when a stop condition halts on a tool-call turn, go-agent can execute pending tools and issue a final no-tools request for a closing assistant message.
- Added Claude and Chat compatibility helpers with tool-use/tool-result handling, image carriers, metadata, and unsupported-content carriers using `original_type`, `data`, and `reason`.

## Mixed-turn orchestration and reliability

- Mixed approval turns now match upstream ordering: when one model turn contains both auto-executable and approval-required tool calls, the auto-executable tools run and their outputs are recorded **before** the conversation pauses for approval. Those recorded outputs are replayed alongside your approve/reject decisions on resume.
- Mixed regular + HITL turns no longer lose work: when a regular tool runs and a later human-in-the-loop tool pauses the same turn, the already-produced regular-tool output is persisted to conversation state and replayed (in correct `function_call` → `function_call_output` order) when the conversation resumes.
- SDK stream and transport errors now surface through every `ModelResult` consumer (`Text`, `TextStream`, `ToolStream`, `FullResponsesStream`, …) instead of a consumer hanging or ending silently.
- `ToClaudeMessage` / `FromClaudeMessages` / `FromChatMessages` are now fallible (`(T, error)`): a real encoding failure is returned/wrapped instead of being degraded into a placeholder value. `ToChatMessage` remains a direct value conversion.
- `ToClaudeMessage` now produces the full Claude assistant-message shape: a Claude `usage` block (`input_tokens`, `output_tokens`, `cache_creation_input_tokens`, `cache_read_input_tokens`), a mapped `stop_reason` (`tool_use` / `end_turn` / `max_tokens`), `stop_sequence`, reasoning rendered as `thinking` blocks, and a top-level `unsupported_content` array for content Claude cannot represent. A `ToClaudeMessage` → `FromClaudeMessages` round trip preserves metadata, reasoning, tool use, and unsupported content.
- The Responses request now pins `service_tier` to `auto`, working around a marshalling bug in the current Go SDK that emitted an invalid `service_tier` token and broke real request serialization.

## TypeScript To Go API Mapping

| TypeScript | Go |
| --- | --- |
| `callModel(...)` | `CallModel(ctx, client, CallModelInput)` |
| `new OpenRouter(...)` wrapper | `NewOpenRouter(OpenRouterOptions)` |
| `tool(...)` | `NewTool[T](ToolConfig[T])` / `MustNewTool[T]` |
| `serverTool(...)` | `NewServerTool(ServerToolConfig)` |
| `result.getText()` | `result.Text(ctx)` |
| `result.getResponse()` | `result.Response(ctx)` |
| `result.getTextStream()` | `result.TextStream(ctx)` |
| `result.getReasoningStream()` | `result.ReasoningStream(ctx)` |
| `result.getToolStream()` | `result.ToolStream(ctx)` |
| `result.getToolCallsStream()` | `result.ToolCallsStream(ctx)` |
| `result.getToolCalls()` | `result.ToolCalls(ctx)` |
| `result.getFullResponsesStream()` | `result.FullResponsesStream(ctx)` |
| `result.getNewMessagesStream()` | `result.NewMessagesStream(ctx)` |
| `createInitialState()` | `CreateInitialState()` |
| `appendToMessages(...)` | `AppendToMessages(...)` |
| `updateState(...)` | `UpdateState(...)` |
| `partitionToolCalls(...)` | `PartitionToolCalls(...)` |
| `stepCountIs`, `hasToolCall`, `maxTokensUsed`, `maxCost`, `finishReasonIs` | `StepCountIs`, `HasToolCall`, `MaxTokensUsed`, `MaxCost`, `FinishReasonIs` |
| `toClaudeMessage` / `fromClaudeMessages` | `ToClaudeMessage` (`(ClaudeMessage, error)`) / `FromClaudeMessages` (`([]…, error)`) |
| `toChatMessage` / `fromChatMessages` | `ToChatMessage` / `FromChatMessages` (`([]…, error)`) |
| `extractUnsupportedContent(message, type)` | `ExtractUnsupportedContent(ClaudeMessage, originalType)` |
| `hasUnsupportedContent(message)` | `HasUnsupportedContent(ClaudeMessage)` |
| `getUnsupportedContentSummary(message)` | `GetUnsupportedContentSummary(ClaudeMessage) map[string]int` |
| `approveToolCalls` / `rejectToolCalls` | `ApproveToolCalls` / `RejectToolCalls` on `CallModelInput` |
| `allowFinalResponse` | `AllowFinalResponse` on `CallModelInput` |
| HITL `onResponseReceived` | `OnResponseReceived` on `ToolConfig[T]` |
| `new HooksManager(custom, opts)` | `NewHooksManager(opts...)` (custom hooks: use `On[P, R](manager, name, entry)`, no upfront registry needed) |
| `manager.on(hookName, entry)` / `manager.off(hookName, handler)` | `manager.OnXxx(entry)` (built-ins) / `On[P, R](manager, name, entry)` (custom); `Off[P, R](manager, name, handler)` |
| `manager.emit(hookName, payload, ctx)` | `manager.EmitXxx(payload, opts)` (built-ins) / `Emit[P, R](manager, name, payload, opts)` (custom) |
| `manager.setSessionId(id)` / `manager.hasHandlers(name)` | `manager.SetSessionID(id)` / `manager.HasHandlers(name)` |
| `manager.drain()` / `manager.abortInflight()` | `manager.Drain()` / `manager.AbortInflight()` |
| `resolveHooks(hooks)` | `ResolveHooks(hooks any) *HooksManager` (accepts `*HooksManager` or `InlineHookConfig`) |
| `isAsyncOutput(value)` | not ported as a standalone predicate — `HookHandlerResult[R].Async` is the typed signal (see `AsyncResult`/`VoidResult`/`SyncResult`) |
| `matchesTool(matcher, toolName)` | `MatchesTool(matcher ToolMatcher, toolName string) bool` |
| `CONVERSATION_STATE_VERSION` | `ConversationStateVersion` |
| `serializeConversationState` / `deserializeConversationState` | `SerializeConversationState(state) (string, error)` / `DeserializeConversationState(json) (ConversationState, error)` |
| `UnsupportedStateVersionError` / `InvalidStateError` | `*UnsupportedStateVersionError` / `*InvalidStateError` |
| `strictFinalResponse` | `StrictFinalResponse` on `CallModelInput` |
| `DEFAULT_FINAL_RESPONSE_DIRECTIVE` | `DefaultFinalResponseDirective` |
| `markMcp(tool)` / `isMcpTool(tool)` | `MarkMcp(tool) Tool` / `IsMcpTool(tool) bool` |
| tool result / stream event `source` | `Source ToolSource` (`ToolSourceClient` / `ToolSourceMCP`) on `ToolExecutionResult`, `ToolStreamEvent`, `ToolResultEvent` |
| `awaiting_client_tools` | `ConversationStatusAwaitingClientTools` |
| `awaiting_async_tools` | `ConversationStatusAwaitingAsyncTools` |
| `tool({ run, lifecycle })` | `ToolConfig.Run` + `ToolConfig.Lifecycle` (`ToolLifecycle*`) |
| `ctx.defer` / `ctx.log` / `ctx.onMessage` | `ToolRunContext.Defer` / `Log` / `OnMessage` |
| deferred `.resolve` / `.fail` / `.cancel` | `TypedTool.Resolve` / `Fail` / `Cancel` |
| `resumeToolResults` | `ResumeToolResults` |
| `tool.agent()` | `NewAgentTool` |
| `result.getUsage()` | `result.Usage(ctx)` |
| `result.getDoomLoopVerdict()` | `result.DoomLoopVerdict(ctx)` |
| `result.getAsyncTasks()` / `cancelTask` / `sendToTask` / `queueUserMessage` | `AsyncTasks()` / `CancelTask` / `SendToTask` / `QueueUserMessage` |
| `createToolSet` | `CreateToolSet` |
| `activeTools`, `doomLoop`, `toolTimeoutMs`, `toolConcurrency`, `asyncTools`, `streamReplay` | `ActiveTools`, `DoomLoop`, `ToolTimeout`, `ToolConcurrency`, `AsyncTools`, `StreamReplay` on `CallModelInput` |

## Compatibility Notes

- The Go SDK does not expose the generated internal hooks package, so `SDKHooks` is adapted to public middleware on `OpenRouterOptions` and installed with `openrouter.WithClient`.
- Request, response, item, stream, usage, and tool union types are aliases to the official Go SDK component types where possible.
- JSON Schema support validates common object/string/number/array/required cases and relies on `invopop/jsonschema` for schema generation; highly specialized draft features remain at the dynamic JSON boundary.
- JavaScript package infrastructure, TypeScript source, Vitest setup, and monorepo release files are intentionally omitted from this Go module.
- `service_tier` is set to `auto` on every request to work around an upstream Go SDK serialization defect; callers may override it on the request as usual.
- The unsupported-content helpers (`HasUnsupportedContent`, `ExtractUnsupportedContent`, `GetUnsupportedContentSummary`) operate on a `ClaudeMessage`, matching the upstream surface. A separate best-effort helper, `ScanUnsupportedContent(any)`, recursively finds carriers in arbitrary values (e.g. converted input-item slices) and is not part of the upstream API.
- Hooks have no runtime schema layer: upstream validates hook payloads/results against Zod schemas at runtime; go-agent's hook payload/result shapes are plain compile-time-typed Go structs (the type system is the validation layer), consistent with the existing "struct tags replace Zod" divergence for tool schemas. A registered handler whose declared type doesn't match the hook it's registered under is skipped with a logged warning rather than causing a runtime schema-validation error.
- `PreToolUseResult.Block`/`BlockReason` and `UserPromptSubmitResult.Reject`/`RejectReason` split upstream's `boolean | string` union field into two Go fields; either one set triggers the same block/reject short-circuit as upstream (`=== true` or a non-empty string).
- A handler's upstream fire-and-forget `AsyncOutput.work?: Promise<unknown>` becomes `AsyncOutput.Work <-chan error` in Go (channels are this port's stream/async primitive, per the existing "channels for streams" divergence); a handler kicks off a goroutine and closes the channel (optionally sending an error first) when its detached work finishes.
- `HooksManager.AbortInflight` cancels each in-flight emit's `context.Context` (threaded through `LifecycleHookContext.Ctx`) rather than firing an `AbortSignal`, per the existing "`context.Context` for cancellation" divergence.
- `HooksManager.Off` is a best-effort match on the handler function's code pointer via `reflect`, since Go function values are not comparable the way upstream compares handler references; the unsubscribe function returned by `On`/`OnXxx` is the precise removal path.
- go-sdk's `OpenResponsesResult` carries a separate `OutputText` convenience field alongside `Output` items (upstream's `output` is the sole content carrier), so go-agent does not port upstream's hard "empty final response is invalid" error — an empty `Output` array is not on its own a reliable invalidity signal in the Go SDK's response shape. go-agent still retries once when a completed run's final response has neither `Output` items nor extractable text after at least one tool round (`StrictFinalResponse` opts out of the retry), but it never turns that into a hard error the way upstream's `validateFinalResponse` does.
- Go's `NewTool[T]` already carries a single input-type parameter without upstream's separate context-schema type parameter; `ToolExecuteContext.Context`/`.Shared` are `map[string]any` by design (idiomatic divergence #5, generics where TypeScript used conditional types), so upstream's contextSchema-type-inference fix (upstream #65, a TypeScript-conditional-type-only change with no runtime behavior) has no Go analog to port.
