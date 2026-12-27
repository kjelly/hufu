# Offline tool execution baseline

> Status: active
> Authority: reference
> Verified-Commit: `9a98ed987ce4f331862ec88c3e9200f84f91c794`
> Supersedes: —
> Superseded-By: —

This inventory for [#366](https://github.com/kjelly/hufu/issues/366) describes the
production revision above. Run the fixtures from the revision containing this
page. All symbols below are under `internal/`. The boundary is one Hufu call.
**Unsupported** means Hufu cannot intercept individual operations inside that
boundary. A reported result does not prove that every nested effect was checked.

| Route and entry | Effective input and existing checks | Effect and result visibility | Offline test |
|---|---|---|---|
| Built-in, `tools.coreTool.Run` | `team.policyGatedTool.Run` checks the outer call including phase, read-only, sequence, artifact scope and applicable commit gate. Core canonicalizes and validates before `before_tool_call`. Permission and configured guards run after replacement. | The handler receives the replacement. Outer checks do not rerun there. The after-hook can change the response seen by the worker in `tool_result`. | `TestCoreToolReviewsHookReplacement`, `TestToolExecution/read`, `TestToolExecution/write` |
| Static MCP, `mcp.mcpAgentTool.Run` | `ExecuteAuthorizedToolResult` matches the live descriptor, validates worker arguments and invokes the context authorizer when present (required for worker policy). `callMCPTool` decodes the JSON for the native name. | Client `CallTool` crosses the server boundary. `PublishToolResult` projects text/media into the worker response. Server internals are **unsupported**. | `TestExecuteAuthorizedToolPreservesAuthorizerForDirectAndGatewayPath` |
| Agent-defined MCP, `mcp.agentMCPServerTool.Run` | The context authorizer, when present, sees input before `AgentMCPServer.executeTool` maps parameters into the shell environment and selects the configured command. | `CombinedOutput` starts the command. Redacted text/error returns to the worker. Nested shell operations are **unsupported**. | `TestAgentSpecificMCPToolDenialPreventsCommand` |
| Dynamic MCP, `team.dynamicToolGateway.Run` | Attempt catalog and schema constrain the target. Scalar conversion precedes `authorizeDynamicLogicalInvocation` (logical grant, permission, worker arguments, artifact scope, read-only, checkpoint, commit gate). The manager rechecks the descriptor. | Search/inspect stay local. Call uses the authorized MCP transport. The logical invocation and bounded `tool_result` identify the target behind the gateway. | `TestToolExecution/mcp`, `TestToolExecution/ungranted`, `TestDynamicToolGatewayCallAppliesLogicalPermissionAndReadOnlyPolicy` |
| Declared step, `team.coordinatorDeclaredToolRunner.RunStructuredStep` | Marshal `ResolvedInput` after selecting the worker tool under the frozen ceiling. Install attempt, path and artifact scope and call `policyGatedTool.Run`. | Selected adapter owns the effect and any later hook. `ExecutionStepResult` carries output, exit and policy verdict to the structured step receipt (`EventStructuredStepReceiptRecorded`). | `TestDeclaredStepObeysStaticToolCeiling`, `TestCoordinatorDeclaredToolRunnerExecutesTypedInputAndRehashesArtifact` |
| Local worker, `team.HufuLocalSubagentProvider.RunAttempt` | Verify resolved tools against the attempt, then expose gated tools to the worker. Each model call to a tool passes its JSON through the policy wrapper and selected adapter. | Adapter executes. Stream and task transcript expose `tool_call` and `tool_result`. Typed submission determines task outcome. | `TestExecuteTaskWorkerUsesResolvedToolsAfterCoordinatorPreflight`, `TestRetryTaskKeepsFrozenStaticToolCeiling` |
| Runtime command/Go, `team.Coordinator.executeRuntimeAction` | Action binding, provider validation and applicable commit gate precede provider `Execute`. Command and Go providers serialize the action and supply the action environment. | Command process or Go runtime executes. Coordinator records `action_completed` or `action_failed` and action evidence. Provider-internal operations are **unsupported**. | `TestCommandActionProviderInjectsEnvironment`, `TestGolangActionProviderUsesWireContractAndActionEnvironment`, `TestResumeInterruptedCatalogActions` |
| Runtime MCP, `team.mcpActionProvider.Execute` | Same action lifecycle. Validate payload against bound schema. Require attempt identity and runtime authorizer. `ExecuteRuntimeTool` checks descriptor and authorization before transport. | Native MCP call returns an action envelope. Policy decisions and action lifecycle events are visible to the coordinator. | `TestMCPCatalogActionRunsThroughTheActionLifecycle`, `TestMCPCatalogActionRejectsBeforeCallingTheTool` |
| External agent, `team.AgentExecutionBackend.RunAttempt` → `CodexSubagentProvider.RunAttempt` | Backend target and attempt checks precede a managed turn with prompt and sandbox options. External tool arguments form inside the backend. | Per-call interception **unsupported**. Turn notifications, transcript and result are observations. The backend integration is paused. | `TestCodexRPCDeliversQueuedTurnAndReplyAtEOF` covers fake transport only |

## Replay

Use the repository toolchain with a warm dependency cache. The fixed shuffle
seed controls test order. Inputs and fake decisions are literal fixtures.
The worker preflight fixture needs a loopback listener. Check verbose output for skips.
No live service, model credentials or real MCP server is required.

```bash
mise exec -- env GOMAXPROCS=2 go test -p 2 ./internal/tools ./internal/mcp ./internal/team -shuffle=366 -count=2 -run '^Test(ToolExecution|CoreToolReviewsHookReplacement|ExecuteAuthorizedToolPreservesAuthorizerForDirectAndGatewayPath|AgentSpecificMCPToolDenialPreventsCommand|DeclaredStepObeysStaticToolCeiling|CoordinatorDeclaredToolRunnerExecutesTypedInputAndRehashesArtifact|MCPCatalogActionRunsThroughTheActionLifecycle|MCPCatalogActionRejectsBeforeCallingTheTool|RetryTaskKeepsFrozenStaticToolCeiling|ResumeInterruptedCatalogActions|CodexRPCDeliversQueuedTurnAndReplyAtEOF|ExecuteTaskWorkerUsesResolvedToolsAfterCoordinatorPreflight|CommandActionProviderInjectsEnvironment|GolangActionProviderUsesWireContractAndActionEnvironment|DynamicToolGatewayCallAppliesLogicalPermissionAndReadOnlyPolicy)$' -v
mise exec -- env GOMAXPROCS=2 go test -p 2 ./internal/team -run '^$' -bench '^BenchmarkToolExecution$' -benchmem -benchtime=100x -count=1
```

| Scenario | Expected decision and observed calls per case |
|---|---|
| Read-only | Granted view reaches the recorder once. Granted write is denied before the recorder (0). |
| MCP grant | Canonical number and boolean reach the fake once. Removing only the target grant yields a policy denial and 0 calls. |
| Hook | One replacement from `before` to `after`, one fake review of `after`. Approval executes `after` once and denial executes nothing. |
| Retry | One scripted worker call sees the frozen view grant and no newly configured bash. This measures worker exposure, without invoking bash. |
| Resume | After event reconstruction, pending and started retryable actions each execute once with the original invocation ID. Both manual cases block with 0 executions. |

No live model calls occur. The hook reviewer and retry worker counts measure
their respective model substitutes. Resume reconstructs the todo list in
process and counts calls after recovery. It does not simulate a machine crash
during an external write.

## Raw sample

Linux/amd64, Go 1.27.5, GOMAXPROCS=2. Each iteration includes the gate or
gateway, fake adapter and response check. Setup is excluded. Timing varies
with host load. These samples are descriptive and impose no threshold.

```text
goos: linux
goarch: amd64
pkg: github.com/kjelly/hufu/internal/team
cpu: Intel(R) Core(TM) i7-6700K CPU @ 4.00GHz
BenchmarkToolExecution/read-2                100              3555 ns/op            2800 B/op         31 allocs/op
BenchmarkToolExecution/write-2               100              1858 ns/op            1381 B/op         20 allocs/op
BenchmarkToolExecution/mcp-2                 100             37450 ns/op           11322 B/op        226 allocs/op
BenchmarkToolExecution/ungranted-2           100             49923 ns/op           14850 B/op        251 allocs/op
```
