# Restart one running service under supervision

For ordinary diagnostics use [ssh-ops](../../ssh-ops/docs/README.md). This
companion team requires a separate restricted deployment. Its only change is
a conditional restart of a running logical service. It cannot start a stopped
service, run a supplied command, change another host, or guarantee rollback.

## Install the guard in an isolated lab first

Use [the synthetic inventory](inventory.yaml) with fresh lab keys and distinct
host pins verified out of band. Keep keys and inventory outside the repository.
For example, configure the operator's local Hufu configuration as follows.

```yaml
restricted-ssh:
  enabled: true
  inventory_path: /etc/hufu/change-inventory.yaml
  max_targets: 1
  allowed_targets: [node-a]
  allowed_operations: [service_status, restart_service]
  credentials:
    observer-key: /etc/hufu/keys/service-guard
```

Follow the [restricted SSH deployment requirements](../../../docs/guides/ssh-tool.md#remote-deployment-requirements).
Use a dedicated account with a forced, administrator-owned service guard,
no shell access, forwarding, PTY, general sudo or ability to edit service
files. Block lateral access and restrict client egress to the selected endpoint.
Grant only the fixed status and conditional restart capabilities. The example
does not install a remote command or grant system privileges.

The guard must validate the complete stdin JSON against the inventory and
its own target ID. Map each approved logical ID to a fixed service and a
predefined health probe. Never pass arbitrary input to a shell. The status
operation returns one JSON line, for example
`{"instance_id":"generation-27","running":true,"healthy":true}`.
Use a unique instance ID on every start (1–128 ASCII letters, digits,
underscores or hyphens). The health check must test readiness independently
of process state. Send no secrets. A failed query exits nonzero.

Serialize changes at the endpoint. Under the same lock, check that the service
is still running and that both `expected_instance_id` and `expected_healthy`
match. Otherwise refuse. Use a restart-if-running primitive that cannot start
a stopped service even if another actor stops it concurrently. Return zero
only after completion. Test stale conditions, conflicting requests, wrong
pins, stopped units and denied shell access in isolation before deployment.
No client precheck alone can close the race at the remote service.

## Preview, review and apply

Configure the worker and coordinator models in your local Hufu configuration.
A CLI `--dry-run` without a semantic model candidate stops at `input_ambiguous`.
The attended preview below uses the model and makes a real read-only query.

```sh
hufu run --agent-team ssh-ops-change --input target=node-a 'Restart web on node-a'
hufu run --tui --agent-team ssh-ops-change --input target=node-a --input mode=apply 'Restart web on node-a'
```

Preview is the default. It runs the status query, planning and review and
stops with a preview diagnostic before approval. Start a fresh run to apply.
Use an attended TUI under a personal OS account. The resolver proposes the
target and logical service. Unknown fields, mismatched targets, raw units and
commands are refused. Check the actual selection even if the model understood
the request differently. The inspector records a baseline. The planner
estimates interruption and sets a verification window of 1–300 seconds.
Missing evidence, a negative review or uncertainty blocks the change.

The runtime dialog defaults to rejection. Inspect the environment, target,
operation, parameters, baseline, plan and deadline. Use Page Up and Page Down
to read the full dialog. Only **Approve once** in this dialog authorizes execution. The local effective user ID identifies the
operator. The approval expires after two minutes. Rejection, cancellation,
missing UI, stale policy or changed baseline requires a fresh plan. No model
response grants permission. Keep the workspace and event log private.

The executor rechecks the baseline and records a one-use intent before
dispatch. The independent verifier makes one fresh status query within the
plan's window, including dispatch and scheduling time. A late observation
can help manual reconciliation but cannot qualify for success. A successful command alone is insufficient. A new running,
healthy instance and a confirmed response are required. The final report
binds actual before and after data and the verification receipt.

If interrupted, preserve the original workspace. Inspect the intent, policy
decisions, plan and review, probe receipts and dispatch outcome. A lost reply
or an intent without a confirmed result requires read-only reconciliation.
Check the service generation and health against the baseline and the remote
audit log. A replacement alone cannot prove who caused it. Treat any doubt
as unknown and escalate to the operator. Never resend automatically, roll
back, or start another apply run to repair a report.
