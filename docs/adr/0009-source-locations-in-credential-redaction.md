# 0009. Distinguish source locations from credential assignments

> Status: proposed
> Authority: reference
> Verified-Commit: `277b7803` (failure evidence)
> Supersedes: —
> Superseded-By: —

- Date: 2026-12-24
- Deciders: Hufu maintainers reviewing [PR #298](https://github.com/kjelly/hufu/pull/298)

## Context and problem statement

[Issue #295](https://github.com/kjelly/hufu/issues/295) records a review
blocked before persistence. The redactor rewrote line ranges and closing
parentheses in synthetic citations such as `token_budget.go:108-129, next`.
The original report's exact punctuation is unavailable.

The redactor already kept an exact `path:line` citation of any file with a
short extension. Earlier revisions of
[PR #298](https://github.com/kjelly/hufu/pull/298) replaced that rule with a
scanner that guessed, from surrounding text, whether a match was a setting or a
citation. It read account pairs, configuration fences and adjacent Han text.
Successive reviews found passwords it exposed and ordinary review prose it
masked. At `277b7803` it masked
`docs/adr/0004-contextual-credential-discovery.md:20`, which the base kept.

## Decision drivers

- Mask credentials before a model result can be accepted or stored.
- Never mask a citation that redaction kept before this change.
- Keep discovery and masking consistent with [ADR 0004](0004-contextual-credential-discovery.md).

## Considered options

1. Extend the context scanner case by case.
2. Keep the existing exact-citation rule and add only the forms issue #295 needs.
3. Carry file identity as structured data instead of redacting free text.

## Decision outcome

Take option 2. A key/value match is a citation when the existing rule accepts
it, or when the match alone is a line range or a citation followed by closing
punctuation. The added forms require a source code extension, a file name with
one dot and no `password` or `passwd` in it, and coordinates of at most six
digits. Han text may follow only a closing bracket. The surrounding text is not
inspected. Option 3 would change result contracts and is outside this issue.

### Consequences

- Redaction keeps everything it kept before this change.
- A credential whose key looks like a source file, such as `token.go`, and
  whose value is a numeric range is now kept. The previous exact `path:line`
  rule already kept such a single number.
- A range or punctuated citation of a document, configuration file or a file
  with `password` in its name is still masked, as it was before.
- Plain text carries no verified file identity.

### Confirmation

Offline regressions run plain text and JSON redaction with fresh learner state.
The integrator accepts the citations, keeps them through journal replay and
report rendering, and rejects the unsafe shapes at `/report` and
`/limitations/0/impact`. The original live review of PR #263 was not rerun.

## Addendum for issue #327

[Issue #327](https://github.com/kjelly/hufu/issues/327) records the same
refusal for `u.TotalTokens == 0` and for `tokenStepAdmission: the next stage
checks usage.` Two more forms are therefore kept. Each is decided from the
match and, for the second, from the two words after it on the same line.

- A spaced `==` is one separator. Its right operand is kept when it is a
  number, a name, a call or an empty string. Any other operand, such as a
  non-empty string literal, is masked and learned like an assigned value.
  Before this change the operator's second character was masked and the
  operand was left in place.
  An operand that holds a key/value pair of its own, such as
  `tokens == check(password=…)`, is decided by that inner pair.
- A lowercase word after `identifier: ` is kept when two more lowercase words
  follow it and the identifier does not end in a credential word.

`:=` keeps the behaviour recorded for issue #276. The known limitations are
listed in the [offline regression map](../reference/hufu-pr-offline-regression.md).
The live review of PR #263 was not rerun.
