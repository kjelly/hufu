# Offline CI failure report

> Status: active
> Authority: reference
> Verified-Commit: — (working tree)
> Supersedes: —
> Superseded-By: —

From the repository root, replay this fixture with Python 3.11+ and an empty
environment. The script reads one JSON array from stdin and prints one JSON
array to stdout. It needs no GitHub access, credentials or saved history.

```sh
env -i "$(command -v python3)" -I -B scripts/ci_failures.py <<'JSON'
[
  {"run_id":10,"job_id":20,"attempt":1,"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","environment_id":3,"test_id":4,"outcome":"fail"},
  {"run_id":10,"job_id":21,"attempt":2,"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","environment_id":3,"test_id":4,"outcome":"pass"}
]
JSON
```

```json
[
  {
    "classification": "flaky",
    "reason": "pass_and_fail",
    "sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "environment_id": 3,
    "test_id": 4,
    "missing": [],
    "observations": [
      {"run_id": 10, "job_id": 20, "attempt": 1, "outcome": "fail"},
      {"run_id": 10, "job_id": 21, "attempt": 2, "outcome": "pass"}
    ]
  }
]
```

Supply one final observation per test and Actions job attempt in a single
repository. Use positive integers for all IDs and the run attempt number.
Assign stable anonymous IDs to each distinct environment (runner image,
toolchain, matrix and build settings) and fully qualified test (including
package and subtest). Use the full 40-digit hexadecimal commit SHA. Keep
the ID mapping private. Omit logs and credentials. Extra fields are ignored.

Only compare `pass` and `fail` for identical SHA, environment and test.
Repeated deliveries of the same run, job and attempt count once per test.
The report orders observations by source and is independent of input order.

| Evidence | Classification |
| --- | --- |
| Both outcomes across distinct jobs | `flaky` |
| At least two failures and no passes | `consistent_failure` |
| Explicit `infra_timeout` job record (test ID optional) | `infrastructure_timeout` |
| One failure, conflicting results for one job, incomplete failure or `unknown` outcome | `insufficient_evidence` |

Use `unknown` for an unexplained failed job. Only supply `infra_timeout`
when infrastructure timeout is established separately. These records and
incomplete records do not vote on test behavior. Invalid IDs appear as
`null`, unrecognized outcomes as `unknown`. The `missing` list names absent
fields or the evidence needed to compare jobs. Pass-only and empty inputs
produce `[]`. Invalid JSON or input other than an array of objects exits unsuccessfully.

These labels describe the supplied sample. They cannot establish a root
cause or detect inconsistent anonymization across exports. Stop invoking
the script to disable reporting. This offline command keeps no state.

## Weekly CI diagnostics

In Actions, choose **CI diagnostics** and **Run workflow** on the default
branch for a manual report. The same workflow runs Mondays at 05:17 UTC.
Use its **Disable workflow** menu item to stop both triggers. Re-enable it
from Actions to resume. For an offline replay with simulated Actions pages
and job logs, run this from the repository root with Python 3.11+.

```sh
python3 -B -m unittest discover -s scripts -p ci_diagnostics_test.py
```

Download the `ci-diagnostics` artifact. Its JSON contains the UTC creation
window, `complete`, `errors` and `items`. Each item has a stable `key` and
`reports` in the format above. The key hashes a JSON tuple of lowercase
repository, lowercase head repository, case-sensitive head branch, package-qualified test ID and
failure signature. The signature hashes normalized test output in order,
ignoring Go test banners, whitespace differences, hex addresses and elapsed
seconds. Job timeouts and unexplained failures use the job name and outcome
instead. A failure without diagnostic text stays scoped to its job as
insufficient evidence. A build error, package exit, unfinished test or
unparseable log marks the job unexplained even when another test failed.
SHA and job environment separate comparisons within a key.

The collector reads completed ci.yml runs created in the last seven days.
It skips cancelled and skipped runs and first-attempt successes. A cancelled
job in any other run is unexplained, because GitHub also reports jobs that
exceed their time limit as cancelled. It reads
all attempts of affected job names, excluding the aggregate ci-success.
Only Go JSON test events in job logs identify individual tests. Job name
and runner labels approximate the environment. A changed runner image,
unstructured output, missing diagnostics or varying message text can
limit comparisons. Passes from unrelated successful runs are outside this
sample. No log text is uploaded by the collector.

One workflow runs at a time. It makes up to 120 sequential GETs, five
100-entry pages per listing, with a 16 MiB response limit, 15-second socket
timeout, four-minute request budget and eight-minute job timeout.
Collection errors or insufficient evidence set `complete` to false and
fail the final step after upload. Treat partial results as leads only.
A hard runner termination can prevent upload. The workflow creates no
issues or pull requests and keeps no deduplication database.

## Controlled repair drafts

Publication is an opt-in Python integration. No scheduled job has write
permission. The offline acceptance test uses local Git fixtures and a
simulated GitHub REST service.

```sh
python3 -B -m unittest discover -s scripts -p 'ci_*test.py'
```

1. In a trusted **read-only** job, call `ci_repair_publish.prepare` with
   the checkout, complete diagnostics, lowercase repository, base branch,
   selected key, frozen case, evaluator settlement and proposed edit.
   Each diagnostics item now includes its hashed `signature`. Recomputing
   the key for the approved repo and base excludes forks and other branches.
   Protect the returned digest independently of the bundle, together with
   the approved repository, base and key. Only trust known producers.
   A digest supplied by the candidate cannot establish provenance.
2. In a separate protected step running trusted publisher code, call
   `publish(bundle, actual_patch, repo=..., base=..., enabled=True,
   authorize=..., serialize=..., request=..., deadline=...)`. Keep credentials
   here only. Never execute or check out candidate code in this step.
   `authorize(repo, base, key, digest)` must confirm the independent approval
   and current write permission. `serialize(repo, key, deadline)` must return
   a context manager holding an exclusive lock across **all** publishers for
   that key, raising TimeoutError on expiry. Use a shared lock service or a
   protected Actions concurrency group covering the entire step. A local
   lock only covers callers sharing it. Deadlines use monotonic seconds.
3. Supply a GitHub transport `request(method, path, body, timeout)` restricted
   to the authorized repository with contents and pull request write access
   and issue read access. Return decoded JSON, or None only for a confirmed
   absent ref. Raise OSError on HTTP or transport errors. Never retry POST.
   The publisher reads up to five 100-entry pages per open listing, checks
   the pinned base before each POST, creates a new ref without force, and
   requests only a draft. It never approves or merges. GitHub cannot atomically
   compare the base with PR creation. Check for later branch movement in review.

Use a standalone `<!-- ci-repair:KEY -->` line with the full key in tracking
bodies. The result includes a reason and known issue or PR numbers.
Inspect open issues, pulls and `ci-repair/KEY` after an unknown result.
After creating the branch or draft, reconciliation reads get up to 15 seconds,
even past the deadline. If they cannot confirm the state, the result is unknown.
A lost write response allows only these reads.
Do not retry until remote state is confirmed. Reuse an existing PR. For
a branch alone, verify its sole parent and full tree against the approved
record before resuming with the same inputs. Stop on collisions. To disable,
omit the enabled argument and revoke the writer credential. To abandon,
close the draft manually and remove only a confirmed owned, unchanged branch
after checking for other users. Unreferenced Git objects may remain.

The integration supplies no credential store, runner or artifact transport.
It inherits the offline verifier's trusted Python arithmetic fixture scope
and supports regular non-executable files. It does not repair Go failures
automatically. Closed tracking records are outside open-record deduplication.
