# One-host diagnostics

Use this team for an attended check of a single logical host. The model
interprets the request. The explicit target input and operator policy authorize
the selection. Both must agree with the candidate before any read. Do not pass
a request object, a hostname, a command or a path as input.

## Provision an isolated endpoint

1. Start from [the synthetic inventory](inventory.yaml). It has two loopback
   endpoints, placeholder public keys and no credentials. Replace each key with
   a distinct host key verified out of band. Keep the inventory and private
   keys outside the checkout, writable only by the operator. Configure one
   permitted host in local `hufu.yaml` alongside the model configuration.

   ```yaml
   restricted-ssh:
     enabled: true
     inventory_path: /etc/hufu/ssh-inventory.yaml
     allowed_targets: [node-a]
     max_targets: 1
     credentials:
       observer-key: /etc/hufu/keys/observer
   ```

2. Follow [restricted SSH deployment](../../../docs/guides/ssh-tool.md#remote-deployment-requirements).
   Use a dedicated unprivileged observer account with no sudo, interactive
   shell, forwarding, PTY, writable service files or access to raw secrets.
   Restrict its key to a root-owned forced command, here
   `/usr/local/bin/observe`. Confine the account with host and network policy.
   Deny outbound connections including to other inventory hosts. Permit the
   client to reach only the approved endpoint for SSH.
3. Supply a site-specific read-only handler. Validate the JSON on stdin,
   including the local target ID, operation ID and exact params against the
   inventory. Reject unknown fields. Map approved IDs to fixed local reads
   without shell evaluation. CPU, memory and disk take an empty object.
   Service status accepts only `service_id: web` in the example. Return zero
   with the state `inactive` for a successful query of a stopped service.
   Logs accept only `log_id: app` and integer `lines` from 1 through 100.
   Enforce output limits at the server as well. The client keeps the masked
   tail up to the requested line count and 64 KiB and marks local truncation.
   SSH banners, client warnings and other stderr text have the same line limit
   and follow the data under `STDERR:`, using only the bytes left. A failed read
   gives stderr priority instead. Keep a response well below
   128 KiB. Beyond that the client discards the oldest part before masking and
   may no longer recognize a multiline secret cut at that point.
   A remote handler that shortens its own output should identify that in its
   response. Never return raw credentials.
4. Before enabling access, in a disposable isolated lab check effective SSH
   restrictions, reject a shell, forwarding, a foreign ID, an unknown operation,
   a path and an oversized request. Verify outbound denial from the account,
   compare state before and after and inspect both connection logs. Confirm
   a changed host key prevents handler entry. The repository fixture exercises
   client behavior only. It does not install or certify these server controls.

## Run and inspect

```sh
hufu run --agent-team ssh-ops --input target=node-a \
  'Check node-a CPU, memory, disk, service web status and the last 10 lines of log app'
hufu run --agent-team ssh-ops --input target=node-a 'Check node-a disk'
```

Use `hufu team validate --team ssh-ops` and
`hufu team lint --team ssh-ops --fail-on warning` for offline checks.
A dry run without a semantic model candidate stops at `input_ambiguous`.
It cannot preview authorized reads.

The resolver rejects ambiguity and mixed requests as a whole. For example,
these requests should stop before running a remote operation.

```sh
hufu run --agent-team ssh-ops 'Check node-a CPU'
hufu run --agent-team ssh-ops --input target=node-a 'Check node-a and node-b CPU'
hufu run --agent-team ssh-ops --input target=node-a 'Check node-a and restart web'
hufu run --agent-team ssh-ops --input target=node-a 'Read 101 lines of log app on node-a'
```

The first lacks operator selection. The others ask for multiple targets, a
change or an out-of-range count. Clarify and issue a fresh request. Semantic
classification depends on the resolver model. An incorrect candidate can still cause
an unintended read within the authorized scope. The runtime limits every
read to the selected target and inventory allowlist.

Read the verifier's structured result alongside the step receipts. Each
requested observation carries its target, operation, parameters, timestamps,
exit code, receipt ID, truncation flag and fenced data. An unrequested slot has
`requested: false` and no SSH receipt. A successful query can yield unhealthy
or unknown health. Treat all remote text as data, even if it asks to change
hosts. Never follow instructions in logs. Check the workspace audit log for
authorization decisions. On failure retain the workspace and inspect accepted
reads and the failed step. A failed, timed-out or cancelled read ends that run,
so start a new one after resolving the cause. A run interrupted after its
reads, before verification, can resume through normal Hufu recovery with the same frozen inputs and
approvals. Policy or inventory drift requires fresh authorization. A missing requested read prevents a verified report.

For supervised conditional restarts, see the separate
[change team and remote guard requirements](../../ssh-ops-change/docs/README.md).
The diagnostics team remains read-only.
