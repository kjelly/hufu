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

## Unattended batches

Use the same ordered input and role restrictions with `--unattended`.
Without a private one-use grant, even the first read stops. The model cannot
issue a grant. Only a row with an explicit change authorization can replace
the **Approve once** dialog. Leave hosts without a durable guard read-only.

### Deploy the guard before allowing changes

For an unattended restart, both status and restart must accept the runtime's
64-character lowercase hex `request_id` parameter. The pinned endpoint must
keep a durable ledger indexed by this ID and bound to its target, service,
operation and exact conditions. A status query with the ID returns one JSON
object. For a previously unused ID, the response has this shape, with the
actual ID echoed in place of the placeholder.

```json
{"state":{"instance_id":"generation-27","running":true,"healthy":true},"receipt":{"request_id":"REQUEST_ID","status":"unused"}}
```

Under the same lock as the conditional restart, reject reused IDs, persist
intent before changing state, and record completion durably before replying.
Preserve unresolved records across remote crashes. Never mark a pending
record unused or infer completion from the current generation. A completed
lookup includes the original and resulting generations.

```json
{"state":{"instance_id":"generation-28","running":true,"healthy":true},"receipt":{"request_id":"REQUEST_ID","status":"completed","before_id":"generation-27","after_id":"generation-28"}}
```

Return a nonzero exit for unsupported, unknown or conflicting lookups.
Reserve exit 75 for a temporary read failure. Authentication, pin, policy,
authorization and semantic verification failures must never use it. Ordinary
attended probes without an ID retain the original single-state format.

### Issue and revoke one grant

Use a dedicated personal OS account, trusted configuration and private
workspace. Keep the configuration tree outside all model-writable paths.
On Linux create `$XDG_CONFIG_HOME/hufu/ssh-grants` (by default
`~/.config/hufu/ssh-grants`) with mode 0700. In this directory atomically
install `active.json` with mode 0600, owned by the approving user. Do not
accept a model-authored file. Check the exact inventory bytes with
`sha256sum`, its version, the service baseline, the operator UID from
`id -u` and the UTC window. Use a fresh unique grant ID for each run.

For a read-only batch use `"max_changes":0`, omit `changes` and list only
the authorized reads. This example authorizes one restart followed by one
read. Replace the illustrative UID, dates and digest. Copy only the exact
`batch` array into the batch input file under the `batch` key.

```json
{
  "id": "lab-run-27",
  "approver_uid": 1000,
  "start": "2030-01-02T10:00:00Z",
  "end": "2030-01-02T10:15:00Z",
  "environment": "lab",
  "policy_version": "fixture-1",
  "inventory_sha256": "REPLACE_WITH_SHA256_OF_THE_APPROVED_INVENTORY",
  "max_hosts": 2,
  "max_changes": 1,
  "batch": [
    {"target_id":"node-a","operation_id":"restart_service","params":{"service_id":"web"}},
    {"target_id":"node-b","operation_id":"cpu","params":{}}
  ],
  "changes": {
    "node-a": {
      "expected_instance_id": "generation-27",
      "expected_healthy": true,
      "verify": "new_running_healthy",
      "within_seconds": 120
    }
  }
}
```

```sh
hufu run --unattended --agent-team ssh-ops-batch --input-file batch.yaml 'Process the supplied batch in order'
```

The plan must fit the approved interval and verification limit (1–300
seconds). A shorter remaining grant, changed order, stale instance, exhausted
budget, unreadable grant, changed key or policy stops execution. Admission
leaves an exclusive `ID.spent` claim in the same directory. Preserve it
through recovery and never reuse an ID. Revoke by removing `active.json`.
Cancellation stops further dispatch. Neither action undoes work already
sent. The inspector and verifier can retry a temporary read at most twice
within remaining time and recovery limits. Dispatch never retries.

### Investigate an interruption

1. Preserve the original workspace, branch, claim, event journal and remote
   ledger. Read the redacted host rows, last confirmed state, request and
   intent IDs, receipt references, stop reason and unstarted targets.
2. With still-valid read authorization compare that ID and both generations
   against the remote ledger. Escalate absent or inconsistent evidence,
   negative health, expiry or revocation. Never issue a second restart to
   repair a report. This restart has no automatic inverse or rollback.
3. For an interrupted run with unchanged policy, keys, inputs and a valid
   original grant, use the original branch and run. The client reconciles
   pending intent read-only. A matching completion still needs independent
   verification in time before any next host. A terminal failure needs
   manual review and fresh authorization for any new work.

```sh
hufu resume --unattended --workspace ./workspace/ssh-ops-batch --branch main --run RUN_ID
```

The offline tests use generated keys and local SSH servers. They exercise
client crashes, exact operation counts, denied work and receipt checks.
Deployment owners must separately verify the forced command, key custody,
host isolation, durable remote locking and storage through host power loss,
probe accuracy, trusted clocks and exclusive local filesystem semantics.
