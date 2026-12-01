# 0004. Contextual credential discovery in source prose

> Status: active
> Authority: reference
> Verified-Commit: `530dce98` (failure evidence)
> Supersedes: —
> Superseded-By: —

- Date: 2026-11-30
- Deciders: Hufu PR #62 implementation and independent architecture review

## Context and problem statement

A learned credential must stay masked when a log echoes it within the
existing suffix tolerance. Code review also feeds the same discovery logic
prose such as a credential-named label followed by a public source identifier.
At `530dce98`, punctuation made such an identifier appear credential-shaped.
The restored prefix matcher then modified an accepted payload's event key.
The team race and CGO-free jobs reproduced the same failure.
[Team race](https://github.com/kjelly/hufu/actions/runs/46436853022/job/141911038364) · [CGO-free](https://github.com/kjelly/hufu/actions/runs/46436853022/job/141911037985)

Independent review found two gaps in narrowly scoped fixes. A global
punctuation rule discarded legitimate literal credentials ending in question
marks. Handling a single suffix at a time left Markdown backticks and
punctuation combinations able to publish a public identifier as a match.

## Decision drivers

- Keep accepted payload bytes, hashes, and event keys stable after source discovery.
- Keep credential masking consistent across global and scoped discovery.
- Preserve the original bytes in assignment, literal quote and structured value paths.

## Considered options

1. Filter each near-prefix through the original credential classifier. This
   loses the expected masking of genuine near-complete echoes.
2. Remove terminal punctuation from every credential candidate. This can
   discard legitimate punctuation-ending literal credentials.
3. Classify weak plaintext colon labels at the shared discovery boundary.

## Decision outcome

Use the shared text scanner for weak colon labels. Treat punctuation and
presentation symbols as framing at either edge of the token. Strip those
edges, including nested Markdown and paired Unicode delimiters, while
preserving an exposed absolute, relative, or home-relative path prefix.
Classify the resulting shape with the shared learner predicate.
Values that pass still reach the learner with their original bytes.
Assignments, structured values, and explicit single- or double-quoted
literals retain their literal boundaries.

### Consequences

- Global and scoped discovery apply one source classification before learning.
- Keyed occurrences still receive the existing masking.
- A bare colon label whose only credential signal is terminal punctuation
  is treated as source prose. Explicit credential registration provides exact
  masking when the surrounding text is ambiguous.

### Confirmation

Cross plain, Markdown and paired-wrapper source identifiers with sentence
and closing delimiters, including nested and Unicode forms. Exercise bare
and wrapped extensionless paths with absolute and relative prefixes. Verify
the same result in global and scoped discovery, accepted payloads, event keys,
and the journal. Verify truncated echoes of punctuation-ending credentials from
assignments, literal quotes and JSON. Require focused race tests, the complete
offline gates and exact-head CI for PR #62.
