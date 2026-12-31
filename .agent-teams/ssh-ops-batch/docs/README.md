# Supervised SSH batches

Use [single-host diagnostics](../../ssh-ops/docs/README.md) for ordinary
checks. This separate team accepts **one to three** explicitly ordered
operations. A target appears once. The operator cap defaults to one even
when the inventory is larger. Never split a rejected request to fit the cap.

## Prepare a lab

Start with [the synthetic inventory](inventory.yaml). Replace every example
pin with the distinct public host key verified out of band for that endpoint.
Use dedicated, unencrypted lab credentials protected by OS permissions.
Keep the inventory, private keys, input file and workspace private and outside
the repository. Follow the [restricted deployment guide](../../../docs/guides/ssh-tool.md)
and the [conditional service guard protocol](../../ssh-ops-change/docs/README.md).
Restrict the account to the fixed observer and service guard entry points,
the exact target ID and logical service allowlist. Disable forwarding, shell,
general sudo and lateral access. A restart must atomically compare the running
instance and health under the remote lock. The guard must report a new
generation and independently check readiness. Hufu does not install the guards.

Example operator configuration for an isolated lab with three approved hosts

```yaml
restricted-ssh:
  enabled: true
  inventory_path: /etc/hufu/lab-inventory.yaml
  max_targets: 3
  allowed_targets: [node-a, node-b, node-c]
  allowed_operations: [cpu, memory, disk, service_status, recent_logs, restart_service]
  credentials:
    observer-key: /etc/hufu/keys/lab
```

## Inspect the preview

Set the complete scope in a file such as `batch.yaml`. The prompt cannot
supply or widen it. Each row supplies one operation with exactly its parameters.

```yaml
batch:
  - {target_id: node-a, operation_id: restart_service, params: {service_id: web}}
  - {target_id: node-b, operation_id: restart_service, params: {service_id: web}}
  - {target_id: node-c, operation_id: service_status, params: {service_id: web}}
```

Use empty `params: {}` for `cpu`, `memory` and `disk`. For `recent_logs`
supply an approved `log_id` and `lines` from 1 to 100. Configure worker
and coordinator models as for the single-host team.

```sh
hufu run --tui --agent-team ssh-ops-batch --input-file batch.yaml 'Process the supplied batch in order'
```

Before any connection Hufu checks the entire list, including the cap,
environment, endpoint and key uniqueness, grants, operation mode and parameter
schemas. A rejection requires correcting the list or policy. Reject the first
dialog for a preview only. Inspect every row and stop condition before choosing
**Confirm batch**. This permits reads. Each change still needs an accepted
plan, independent review, **Approve once**, an unchanged baseline, a confirmed
reply and a fresh successful verification within the planned deadline.
No subsequent host can start until the previous receipt is accepted.

## Stop and recover

Inspect the terminal report for the batch ID, ordered hosts, receipt IDs,
totals and stop reason. The outcome remains incomplete on a failed check,
denial, cancellation, timeout, revocation or unknown result. A completed
diagnostic records an observation, without asserting that the service is
healthy. Inspect the corresponding task evidence for the readings.

After an interruption preserve the original workspace and inspect its event
journal. Use the original branch and run with the attended resume command.

```sh
hufu resume --tui --workspace ./workspace/ssh-ops-batch --branch main --run RUN_ID
```

Check that the proposed continuation starts at the first unfinished host.
Do not change the order, keys or policy. A different list needs a new batch.
If the process dies while a restart awaits approval, no restart was sent, but
resume blocks that dispatch for manual handling and stops the batch.
An unresolved intent permits only read-only reconciliation. Check the remote
audit log and service generation manually. A changed generation alone cannot
prove that this operation succeeded. Never resend a pending restart, roll
back completed hosts or skip an unresolved position. A terminally failed
workflow stays stopped. Resolve the failure before planning any new work.
