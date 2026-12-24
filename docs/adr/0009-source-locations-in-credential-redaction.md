# 0009. Distinguish source locations from credential assignments

> Status: proposed
> Authority: reference
> Verified-Commit: `81e4d4d2` (failure evidence)
> Supersedes: —
> Superseded-By: —

- Date: 2026-12-24
- Deciders: Hufu maintainers reviewing [PR #298](https://github.com/kjelly/hufu/pull/298)

## Context and problem statement

[Issue #295](https://github.com/kjelly/hufu/issues/295) records a review
blocked before persistence. The redactor rewrote line ranges and closing
parentheses in synthetic citations such as `token_budget.go:108-129, next`.
The original report's exact punctuation is unavailable.

Successive fixes broadened the source exemption. At `619f4912` the scanner
recognized Unicode punctuation but stripped only ASCII punctuation. A
full-width semicolon therefore qualified the rest of a password as prose.
The integrator accepted three unsafe synthetic submissions as completed
tasks because redaction left both model fields unchanged.

At `81e4d4d2`, the scanner read the colon in `username := config.User` as
a settings delimiter. A citation on the next line was then masked. The
offline integrator rejected the legal report with `structured_payload_invalid`
at both model fields. The account controls had tested real pairs without
a neighboring source declaration.

## Decision drivers

- Mask credentials before a model result can be accepted or stored.
- Preserve valid evidence, payload hashes and replay across agent teams.
- Keep discovery and masking consistent with [ADR 0004](0004-contextual-credential-discovery.md).

## Considered options

1. Mask every credential-shaped match, including source references.
2. Extend the existing punctuation and filename exceptions case by case.
3. Classify settings and source syntax together in the shared text scanner.

## Decision outcome

Use the shared scanner. Give recognized configuration fences and paired
account assignments priority over source syntax, even for exact line numbers.
Check the source extension, bounded coordinates, name and surrounding text.
Examine the suffix after consuming the separator. When another assignment
follows, process its key and full value independently. Keep the existing
pre-persistence stability check and result contract intact.

Account detection excludes source operators such as `:=` and `==`. In
source fences a selector assignment can provide additional code context.
An account name can begin a citation list only when the entire remainder
contains coordinates and separators. At `a82cf2ed`, checking one separator
misclassified `username.go:45 demo` and `user.go:45;` in opposite directions.
Bare numeric account pairs remain masked. A citation list needs a source
fence, a path or matched wrappers. Explicit configuration fences retain
priority. Outside them, a path before the key is evidence of a source file:
such a citation neither establishes account context nor is masked because of
it. At `119c0be6`, `internal/auth/login.go:45` followed by prose masked the
next citation. When Han
text touches a separator, require matched citation delimiters or a sequence of
adjacent citations before preserving that text.

### Consequences

- Ordinary source citations survive without teaching the learner a line range.
- Ambiguous password-shaped strings can lose a legitimate citation.
- Plain text carries no verified file identity. A standalone compound key
  with the same spelling and value as an allowed source reference can still
  be ambiguous. Structured credential fields retain their own key checks.

### Confirmation

The offline regressions exercise plain text and JSON with independent
learner state. They cover Unicode punctuation, mixed scripts, adjacent
assignments and numeric ranges. The integrator rejects all nine unsafe
submissions at `/report` and `/limitations/0/impact` without exposing the
fixture secrets. For a valid submission it preserves the fields, recomputed
payload hash and receipt through journal replay and final report rendering.
The original live review of PR #263 remains outside this offline evidence.
