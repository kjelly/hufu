# Configuration Path Expansion

> Status: active
> Authority: reference
> Verified-Commit: — (working tree; pending commit)
> Supersedes: —
> Superseded-By: —

This reference defines Hufu's single-pass path expansion rules and documents the
path-field inventory across global/project `hufu.yaml`, `team.yaml`, and agent
frontmatter (`*.md`).

## Single-pass expansion contract

[Go function: ExpandConfigPath](../../internal/config/path_expand.go) performs
single-pass, shell-free expansion on supported filesystem-path fields after the
effective setting has been selected:

- **Supported syntax**:
  - Leading `~` or `~/` resolves via `os.UserHomeDir()`.
  - `$VAR` and `${VAR}` (matching `^[A-Za-z_][A-Za-z0-9_]*$`) resolve via
    `os.LookupEnv`.
  - `$$` escapes a literal `$` (for example `$$HOME` -> `$HOME`, `cost$$100.yaml` -> `cost$100.yaml`).
- **Non-recursive**: Expanded values from `~` or environment variables are
  written directly without re-scanning for `$VAR`, `~`, or `$$`.
- **No shell execution**: Command substitutions (`$(...)`), parameter
  expressions (`${VAR:-default}`), and bare/numeric `$` references are
  rejected instead of invoking a shell; glob characters (`*`, `?`, `[...]`) are
  not expanded and remain literal.
- **Literal non-prefix `~`**: `~otheruser`, `~otheruser/file.yaml`, and
  non-leading `~` (such as `dir/~/file.yaml`) remain literal and are never
  mapped to the current user's home directory.
- **Fail closed without value leakage**: Empty paths, unset or empty variables,
  whitespace-only expanded results, and home-directory resolution failures
  abort with an error identifying the source file, profile, flag/field, and
  variable name, without printing environment variable values.
- **Configured values in file errors**: When a profile-expanded
  `--input-file` or `--var-file` cannot be read or parsed, the error and the
  `*fs.PathError` inside it name the configured value (such as
  `$REVIEW_TOKEN/vars.env`) instead of the expanded path. Input evidence
  records the same value.
- **Preserved relative base**: Relative paths (such as `./vars.yaml`) stay
  relative to the process working directory rather than the directory of
  `~/.config/hufu/hufu.yaml`.
- **Effective-value timing and CLI precedence**: Profile expansion runs only for the
  selected profile's effective values in
  [Go function: applyConfiguredProfile](../../cmd/hufu/profile.go) after
  explicit CLI flag precedence checks (`flag.Changed`). Unselected profiles,
  overridden global profile entries, and flags overridden on the CLI are not
  expanded and do not fail if they reference unset variables.
- **Profile values, YAML lists, and CLI repeatable flags**: In `hufu.yaml`,
  `profiles.<name>.input-file` and `profiles.<name>.var-file` accept either a
  scalar string or a YAML list of strings (`[a.yaml, b.yaml]` or block `- ...`).
  List element positions are preserved during YAML decoding (`null`, `~`, and
  blank `-` entries remain `""` at their exact index rather than being dropped).
  After profile selection and CLI precedence (`flag.Changed`), an active list is
  validated and expanded atomically item-by-item before mutating flags: empty
  lists (`[]`), `null`/blank entries, `""`, whitespace-only items, and missing
  env vars fail closed with source file, profile, flag, and 1-based item index
  without leaking variable values. Order, spaces, and literal commas are
  preserved (later `var-file` entries override earlier same-named keys). Passing
  `--input-file` or `--var-file` on the CLI (once or repeatedly) replaces the
  same-named profile scalar or list as a whole, so overridden or unselected
  profile lists never block execution. CLI `-i @file` and `--input @file` count
  as `--input-file file`. Direct `name=value` assignments keep profile files.
  A profile `input` value starting with `@` is rejected. Use `input-file`.
  Single-value flags and non-allowlisted
  repeatable profile flags reject YAML lists explicitly. A scalar profile key
  with no value (`dry-run:`, `var-file:`) still decodes to `""` and is
  validated by its flag unless overridden on the CLI.

## Repeatable profile flag inventory

`input-file`, `var-file` and `allow-path` accept YAML lists in `profiles.<name>`.
All other flags in `profiles.<name>` require scalar values and reject YAML
sequences explicitly:

| Flag | CLI binding | Profile YAML shape | Semantics & precedence |
| --- | --- | --- | --- |
| `input-file` | `StringArrayVar` | Scalar or YAML list (#258) | Single-pass expanded per item in order; literal commas preserved; CLI `--input-file` or `-i @file` replaces profile setting as a whole |
| `var-file` | `StringArrayVar` | Scalar or YAML list (#258) | Single-pass expanded per item in order; later files override earlier keys; literal commas preserved; CLI `--var-file` replaces profile setting as a whole |
| `worker-model` | `StringSliceVar` | Scalar string only | Comma-separated `agent=target` pairs via pflag; CLI `--worker-model` merges per agent and CLI `-m`/`--model` suppresses profile entries; YAML list rejected |
| `allow-path` | `StringSliceVar` | Scalar or YAML list | Each occurrence uses pflag CSV syntax before expansion. CLI occurrences replace the entire profile value |
| `image` | `StringArrayVar` | Scalar string only | YAML list rejected in profiles; CLI `--image` remains repeatable and ordered, without config expansion |
| `var`, `input`, `skill`, `inherit-result`, `repair-reference`, `ignore` | `StringArrayVar` | Scalar string only | Non-path repeatable CLI flags; YAML list rejected in profiles; repeated flags remain available on the CLI |

## Workspace selection and authorization

A profile can set either `workspace` or `workspace-root`. On `run`, the first
selects an exact directory and the second appends the team name once. A
command that supplies a workspace through the workspace manager, explicit
flags or recovery ignores the manifest default. A loader that uses the
manifest default expands it relative to the working directory.

An `allow-path` list repeats the flag. For example,
`allow-path: ['~/one,./two', '"./a,b",$EXTRA']` grants four paths, even
when `EXTRA` contains a comma. Direct `--allow-path` arguments are also
expanded after pflag parsing. The CLI replaces only the corresponding profile
flag. Project `allowed-paths` replaces a non-empty user list when the project
supplies a non-empty list. Team and CLI grants remain additive. The team
`restricted-path` overrides the project or user setting and agents can
supply their own restricted bash search path.

Expansion does not grant exceptions to workspace isolation, sandbox rules,
or canonical path and symlink checks. The launch policy records a digest of
configured grants and restricted paths, including per-agent settings. Restore
the original values and grant order when reopening the same workspace.
A changed digest stops resume before provider preflight. Use a compatible
profile to supply the original grants on `resume`, which has no direct
`--allow-path` or `--workspace-root` flag. Selecting a different
workspace selects its own history. A historical launch with no digest cannot
prove equivalence to newly configured grants.

## Path-field inventory and support table

### Global and project `hufu.yaml`

| Field | Semantics | Status | Notes |
| --- | --- | --- | --- |
| `profiles.<name>.input-file` | Typed run input file (`--input-file`) | single-pass (#251, #258) | Scalar string or YAML list; relative to CWD; expanded item-by-item after selection and CLI override |
| `profiles.<name>.var-file` | Template variable file (`--var-file`) | single-pass (#251, #258) | Scalar string or YAML list; relative to CWD; expanded item-by-item after selection and CLI override |
| `profiles.<name>.workspace` | Exact team workspace (`--workspace`) | single-pass | Exact directory on run |
| `profiles.<name>.workspace-root` | Workspace parent root (`--workspace-root`) | single-pass | Team name appended once on run |
| `profiles.<name>.allow-path` | Allowed path flag (`--allow-path`) | single-pass | One CSV record per occurrence, parsed before expansion |
| `profiles.<name>.agent-team-search-path` | Team search path (`--agent-team-search-path`) | unchanged | Comma-separated flag string; unexpanded |
| `profiles.<name>.image` | Image attachment path (`--image`) | unchanged | Passed verbatim to `--image` |
| `allowed-paths` | Top-level allowed path list | single-pass | Each list entry is one path, relative to the working directory |
| `restricted-path` | Restricted bash path (`--rbash`) | single-pass | Single string, passed to restricted bash after expansion |
| `shell` | Configured shell path/name | unchanged | Unexpanded string |

### `team.yaml`

| Field | Semantics | Status | Notes |
| --- | --- | --- | --- |
| `workspace` | Team default workspace path | single-pass | Expanded only when the loader uses the team default |
| `allowed-paths` | Team allowed filesystem paths | single-pass | Each list entry is one path, relative to the working directory (scalar values split on commas) |
| `restricted-path` | Team restricted bash path | single-pass | Single string, passed to restricted bash after expansion |
| `skills` | Skill references or `SKILL.md` paths | unchanged | Legacy `expandSkillPath` (`os.ExpandEnv` + `~`) |
| `belief.model-file` / `belief.policy-file` | Team-local relative belief files | unchanged | Opened relative to team directory (`filepath.IsLocal` / `os.Root`) |
| `diagnostic-loop.model-file` / `policy-file` / `adapter-file` | Team-local diagnostic files | unchanged | Opened relative to team directory |
| `action-providers.<cap>.dir` | Working directory for command provider | unchanged | Passed to command working directory |
| `verification.path` | File path for file-based verification | unchanged | Preserved as authored |
| `shell` | Team default shell | unchanged | Preserved as authored |

### Agent frontmatter (`*.md`)

| Field | Semantics | Status | Notes |
| --- | --- | --- | --- |
| `allowed-paths` | Per-agent allowed filesystem paths | single-pass | Each list entry is one path, relative to the working directory (scalar values split on commas) |
| `restricted-path` | Per-agent restricted bash path | single-pass | Single string, passed to restricted bash after expansion |
| `skills` | Per-agent skill references or paths | unchanged | Legacy `expandSkillPath` |
| `mcp-tools.<name>.dir` | Working directory for inline MCP tool | unchanged | Preserved as authored |
| `shell` | Per-agent shell override | unchanged | Preserved as authored |

### Non-path fields (never expanded)

Hufu never performs whole-file `os.ExpandEnv` or recursive YAML string
substitution. Non-path fields keep literal `$HOME`, `${VAR}`, `~`, and `$$`
verbatim:

- Prompts and `--template` payloads
- `vars:` in `hufu.yaml` and `team.yaml`, `--var`, and values loaded from `--var-file`
- Typed `inputs:` schema definitions, defaults, resolvers, `--input`, and values loaded from `--input-file`
- `model`, `worker-model`, `coordinator-model`, `sidecar-model`, `guard-model`, `judge-model`, `plan-reviewer-model`
- `provider-url`, `provider-api-key`, `providers`, `backends`, and `execution-routes`
- `hooks`, `acceptance`, `rollback`, `action-providers.<cap>.command`, and `mcp-servers` command/args

## Known limitations

- Only the fields marked single-pass use this syntax. Search paths,
  attachments, skills, requirement checks, shell settings, provider commands
  and tool arguments retain their existing rules.
- Expansion diagnostics omit substituted values. Resolved workspace names
  can still appear in normal workspace output. Use path variables for
  directories and keep credentials out of paths.
- `~otheruser` is treated as a literal path component and is not resolved via
  system user databases.
- Windows `%VAR%` and `~\` syntax are not supported; Hufu targets POSIX-style
  `~/`, `$VAR`, and `${VAR}`.
- `hufu config show <profile>` displays the raw configured `profiles` entry
  rather than runtime-expanded paths because expansion depends on the active
  process environment and CLI overrides at command execution time.
