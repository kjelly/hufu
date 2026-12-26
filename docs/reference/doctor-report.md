# Doctor preflight report

> Status: active
> Authority: reference
> Verified-Commit: 2026-10-10
> Supersedes: —
> Superseded-By: —

`hufu doctor` runs provider, model, workspace, team-contract, event-integrity,
and recovery-readiness checks without starting an agent or performing recovery.
The default rendering writes human-readable diagnostics to stderr. Use
`hufu doctor --output json` to write exactly one versioned JSON object to stdout,
including when a check fails and the command exits nonzero. `--json` is an alias.

Doctor needs a workspace to test writes and inspect session history. Before
your first team run, use `hufu doctor --workspace <dir>` with a writable
directory you intend to use. This checks that directory only. To check the
default managed workspace, run a team first, then run `hufu doctor` again.
If no active workspace can be resolved and you omit `--workspace`, doctor
exits with status 1. In both formats, `workspace.writable` fails and
`events.integrity` and `recovery.unresolved` are `unknown`.

```json
{
  "schema_version": 1,
  "status": "degraded",
  "checks": [
    {
      "id": "recovery.unresolved",
      "status": "warning",
      "message": "1 unresolved high-risk task(s)",
      "count": 1
    }
  ]
}
```

The report status is `failed` if any check fails, `degraded` if no check fails
but at least one is `warning` or `unknown`, and `ready` otherwise. Only
`failed` returns a nonzero exit code. Checks are sorted by `id`, optional
`subject`, and message. Consumers should use `id`, `status`, and the optional
numeric `count`, not parse `message`.

Provider failures include an optional `reason_code` and, for an HTTP error,
numeric `http_status`. These additive schema-version-1 fields carry only
runtime-owned diagnostics; neither the raw error nor the response body is
rendered. Text mode uses the same safe message, including HTTP status when
available.

| Provider reason code | Meaning |
| --- | --- |
| `invalid_request` | The provider request configuration is invalid. |
| `request_cancelled` | The request was cancelled. |
| `timeout` | The request exceeded its deadline or a network timeout. |
| `dns_failed` | The provider hostname could not be resolved. |
| `connection_refused` | The provider refused the connection. |
| `tls_failed` | TLS certificate verification failed. |
| `transport_failed` | Another transport failure prevented the request. |
| `http_error` | The provider returned a non-200 status; `http_status` is present. |
| `invalid_model_list` | The successful HTTP response could not be decoded as a model list. |

Each `models.resolved` check also includes `model_state`: `configured` means
there is a target at the inspected CLI/global configuration level; `deferred`
means the team or agent may select it later. A deferred check remains `pass`
because omission at this level is valid. It does not certify that an effective
model has been selected or that a model call will succeed. For a target such as
`other/foo`, doctor checks `foo` against backend `other`. Bare names use
`default-llm-backend`, which defaults to `ollama`. Agent targets such as
`codex/foo` skip model checks.

Doctor fetches each required list once and directs single-model lookups to
the same backend. An unavailable endpoint or failed list request produces
a `model_unconfirmed` warning for that role. A successful empty list still
skips comparison. The separate `provider.reachable` check always tests the
built-in provider and can fail even when a named backend serves the worker.
List requests and lookups share a 15-second budget by default, with a
5-second default per request. The `timeouts.provider` setting overrides
both defaults.

A provider's model list does not bound what it serves. Ollama, for example,
serves cloud models that its list omits. When a configured target is not in
the list, doctor asks the provider to describe that one model by name through
the OpenAI-compatible `GET /models/{model}` endpoint, the same request run
startup uses to validate a model. It generates nothing and spends no model
quota. The check then carries one of these `reason_code` values; a listed
model carries none.

| Model reason code | Status | Meaning |
| --- | --- | --- |
| `model_served_unlisted` | `pass` | The provider answered the lookup with HTTP 200 although its list omits the model. |
| `model_not_found` | `fail` for worker and coordinator, `warning` for other roles | The provider answered the lookup with HTTP 404. |
| `model_unconfirmed` | `warning` | The endpoint or list was unavailable, or the lookup gave another result, for example a timeout, a server error or a rejected model name. |

After a single-model lookup, `model_not_found` and `model_unconfirmed` messages name the flag or
configuration key that set the target, or the role it falls back to.

HTTP 404 also covers a provider that has no single-model endpoint and a name
the endpoint cannot route. Ollama answers 404 for an unlisted name with a
namespace, such as `library/<model>:cloud`, so doctor reports those as
`model_not_found` even when a run could use them. `hufu team check --online`
applies the same lookup to each role target and reports
`role_model_served_unlisted`, `role_model_missing` or `role_model_unconfirmed`.
There an unconfirmed required role has status `unknown`, which fails online
readiness, while doctor only warns.

| Check ID | Meaning |
| --- | --- |
| `provider.api_protocol` | Configured protocol selection for a backend; carries `api_protocol.requested`, `effective`, `source` and `binding_version`. This configuration-only check performs no generation probe. |
| `provider.api_protocol.configuration` | Invalid backend/protocol configuration; emitted on failure without raw values or credentials. |
| `provider.reachable` | Configured provider responds and reports model availability. |
| `models.configuration` | Model override configuration can be resolved; emitted on failure. |
| `models.resolved` | Role model configuration, provider-list comparison and single-model lookup; `subject` names the role. |
| `workspace.writable` | The active managed workspace or explicit `--workspace` directory admits an exclusive, temporary write probe. |
| `teams.discovery` | Team search paths can be scanned. |
| `teams.contract` | Loaded team execution targets and verifier contracts are valid; `subject` identifies a team or finding. |
| `runtime.store` | `runtime.sqlite` opens read-only with a known schema, or does not exist yet. A retired file-based workspace (`session.json` or `logs/event_store.jsonl` without `runtime.sqlite`) fails; when this check fails, `events.integrity` and `recovery.unresolved` are `unknown`. |
| `events.integrity` | The entire existing event chain validates, or no history exists. |
| `recovery.unresolved` | Active-branch high-risk tasks with `partial` or `unknown` recovery state. |

`recovery.unresolved.count` is present only when an existing checkpoint and
valid active-branch projection support a count, including zero. If both event
history and the checkpoint are absent, the check says `no prior session` and
has no count. If history exists but the checkpoint is absent, it is `unknown`
without a count. With a valid event chain, a malformed or unreadable checkpoint
or invalid active branch lineage makes `recovery.unresolved` `fail`, without a
count. If the event chain is corrupt, `events.integrity` is `fail` and
`recovery.unresolved` is `unknown`, without a count; checkpoint and lineage
checks do not proceed until the chain can be trusted. None of these cases is
reported as a zero count. Doctor never executes reconciliation or grants retry
permission.

Reports do not include event payloads, task output, prompts, commands,
provider credentials, or raw provider URLs. The temporary workspace probe
does not overwrite the historical `.hufu-doctor-probe` filename or any other
pre-existing file.
