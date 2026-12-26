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
- **Effective-value timing and CLI precedence**: Expansion runs only for the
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

Only `input-file` and `var-file` accept YAML lists in `profiles.<name>` (#258).
All other flags in `profiles.<name>` require scalar values and reject YAML
sequences explicitly:

| Flag | CLI binding | Profile YAML shape | Semantics & precedence |
| --- | --- | --- | --- |
| `input-file` | `StringArrayVar` | Scalar or YAML list (#258) | Single-pass expanded per item in order; literal commas preserved; CLI `--input-file` or `-i @file` replaces profile setting as a whole |
| `var-file` | `StringArrayVar` | Scalar or YAML list (#258) | Single-pass expanded per item in order; later files override earlier keys; literal commas preserved; CLI `--var-file` replaces profile setting as a whole |
| `worker-model` | `StringSliceVar` | Scalar string only | Comma-separated `agent=target` pairs via pflag; CLI `--worker-model` merges per agent and CLI `-m`/`--model` suppresses profile entries; YAML list rejected |
| `allow-path` | `StringSliceVar` | Scalar string only | Preserves pflag comma-separated parsing; YAML list rejected; path expansion deferred (#215) |
| `image` | `StringArrayVar` | Scalar string only | YAML list rejected in profiles; CLI `--image` remains repeatable and ordered; path expansion deferred (#215) |
| `var`, `input`, `skill`, `inherit-result`, `repair-reference`, `ignore` | `StringArrayVar` | Scalar string only | Non-path repeatable CLI flags; YAML list rejected in profiles; repeated flags remain available on the CLI |

## Path-field inventory and support table

Fields implemented with the shared single-pass helper in #251 are marked
**single-pass (#251)**. Fields whose existing behavior is preserved until
follow-up #215 are marked **existing / deferred (#215)**.

### Global and project `hufu.yaml`

| Field | Semantics | Status | Notes |
| --- | --- | --- | --- |
| `profiles.<name>.input-file` | Typed run input file (`--input-file`) | single-pass (#251, #258) | Scalar string or YAML list; relative to CWD; expanded item-by-item after selection and CLI override |
| `profiles.<name>.var-file` | Template variable file (`--var-file`) | single-pass (#251, #258) | Scalar string or YAML list; relative to CWD; expanded item-by-item after selection and CLI override |
| `profiles.<name>.workspace` | Exact team workspace (`--workspace`) | existing / deferred (#215) | Passed verbatim to `--workspace` in #251 |
| `profiles.<name>.workspace-root` | Workspace parent root (`--workspace-root`) | existing / deferred (#215) | Passed verbatim to `--workspace-root` in #251 |
| `profiles.<name>.allow-path` | Allowed path flag (`--allow-path`) | existing / deferred (#215) | Passed verbatim to `--allow-path` in #251; `buildAllowedPaths` normalizes via `os.ExpandEnv` + `~` |
| `profiles.<name>.agent-team-search-path` | Team search path (`--agent-team-search-path`) | existing / deferred (#215) | Comma-separated flag string; unexpanded in #251 |
| `profiles.<name>.image` | Image attachment path (`--image`) | existing / deferred (#215) | Passed verbatim to `--image` in #251 |
| `allowed-paths` | Top-level allowed path list | existing / deferred (#215) | Legacy `os.ExpandEnv` + `~` normalization in `normalizeAllowedPaths` |
| `restricted-path` | Restricted bash path (`--rbash`) | existing / deferred (#215) | Passed verbatim from config |
| `shell` | Configured shell path/name | existing / deferred (#215) | Unexpanded string |

### `team.yaml`

| Field | Semantics | Status | Notes |
| --- | --- | --- | --- |
| `workspace` | Team default workspace path | existing / deferred (#215) | Existing team workspace resolution preserved |
| `allowed-paths` | Team allowed filesystem paths | existing / deferred (#215) | Legacy `os.ExpandEnv` + `~` + `filepath.Abs` in `expandAllowedPaths` |
| `restricted-path` | Team restricted bash path | existing / deferred (#215) | Legacy `os.ExpandEnv` + `~` in team parser |
| `skills` | Skill references or `SKILL.md` paths | existing / deferred (#215) | Legacy `expandSkillPath` (`os.ExpandEnv` + `~`) |
| `belief.model-file` / `belief.policy-file` | Team-local relative belief files | existing / deferred (#215) | Opened relative to team directory (`filepath.IsLocal` / `os.Root`) |
| `diagnostic-loop.model-file` / `policy-file` / `adapter-file` | Team-local diagnostic files | existing / deferred (#215) | Opened relative to team directory |
| `action-providers.<cap>.dir` | Working directory for command provider | existing / deferred (#215) | Passed to command working directory |
| `verification.path` | File path for file-based verification | existing / deferred (#215) | Preserved as authored |
| `shell` | Team default shell | existing / deferred (#215) | Preserved as authored |

### Agent frontmatter (`*.md`)

| Field | Semantics | Status | Notes |
| --- | --- | --- | --- |
| `allowed-paths` | Per-agent allowed filesystem paths | existing / deferred (#215) | Legacy `expandAllowedPaths` (`os.ExpandEnv` + `~` + `filepath.Abs`) |
| `restricted-path` | Per-agent restricted bash path | existing / deferred (#215) | Preserved as authored |
| `skills` | Per-agent skill references or paths | existing / deferred (#215) | Legacy `expandSkillPath` |
| `mcp-tools.<name>.dir` | Working directory for inline MCP tool | existing / deferred (#215) | Preserved as authored |
| `shell` | Per-agent shell override | existing / deferred (#215) | Preserved as authored |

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

- Only `profiles.<name>.input-file` and `profiles.<name>.var-file` use the
  single-pass helper (#251) and support YAML lists (#258). Other repeatable
  profile flags (`worker-model`, `allow-path`, `image`, `var`, `input`,
  `skill`, etc.) remain scalar strings in `hufu.yaml` profiles and reject YAML
  lists; repeated flags can still be passed on the command line. Profile
  `workspace`, `workspace-root`, `allow-path`, and top-level/team
  `allowed-paths` and `restricted-path` keep their existing behavior until #215.
- `~otheruser` is treated as a literal path component and is not resolved via
  system user databases.
- Windows `%VAR%` and `~\` syntax are not supported; Hufu targets POSIX-style
  `~/`, `$VAR`, and `${VAR}`.
- `hufu config show <profile>` displays the raw configured `profiles` entry
  rather than runtime-expanded paths because expansion depends on the active
  process environment and CLI overrides at command execution time.
