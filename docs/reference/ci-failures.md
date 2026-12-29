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
the script to disable reporting. There is no scheduler or state to remove.
