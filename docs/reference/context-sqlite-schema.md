# Canonical context SQLite schema

> Status: active
> Authority: reference
> Verified-Commit: `6ab9951`
> Supersedes: `archive/migration-reports/context-phase1.md`
> Superseded-By: —

`workspace/context.sqlite` is the canonical store for context records. It is
opened in WAL mode with a five-second busy timeout; Markdown remains a derived
human-readable projection, never an authoritative input.

## Schema migrations

Migrations are immutable definitions in `internal/context/sqlite_repository.go`.
`schema_migrations` records each version, name, application timestamp, and the
SHA-256 checksum of its SQL. Opening a store rejects a checksum mismatch. When
an existing store requires a new migration, hufu creates a timestamped
`context.sqlite.bak-*` recovery copy first.

| Version | Name | Purpose |
| --- | --- | --- |
| 1 | `initial_context_store` | Creates canonical records, edges, events, and the FTS5 projection. |
| 2 | `context_events_type_index` | Adds an event-type index for revision and audit queries. |
| 3 | `branch_id_lifecycle_schema` | Adds branch scope and explicit candidate/confirmed/rejected lifecycle state. |
| 4 | `outcome_driven_experience` | Adds experience aggregates, idempotent observations, and versioned learning policy snapshots. |
| 5 | `memory_consolidation_proposals` | Adds reviewable canonical-memory consolidation proposals. |
| 6 | `ltm_promotion` | Adds review-gated LTM promotion proposals, immutable source snapshots, and the lifecycle-event outbox. |
| 7 | `typed_context_activation_outcomes` | Adds typed activation dimensions and outcome observations. |
| 8 | `context_outcome_execution_linkage` | Links outcome observations to canonical execution identities. |
| 9 | `semantic_embedding_generations` | Adds rebuildable, generation-scoped semantic embedding projections. |
| 10 | `promotion_generated_draft_hash` | Records each promotion proposal's generated draft hash so operator edits can be distinguished from the model draft. |
| 11 | `context_pair_judgments` | Adds model judgments about pairs of existing persistent memories and their human review state (memory conflicts). |
| 12 | `experience_strong_evidence_recency` | Adds `experience_aggregates.last_strong_evidence_at`, the last time an item received strong evidence; knowledge staleness is measured from it. Earlier rows read 0 (unknown) until rebuilt. |
| 13 | `semantic_inventory_policy_and_exclusions` | Adds `identity_scheme` and `inventory_policy` to semantic generations, keys the active index by inventory policy, and adds `context_embedding_exclusions`. Earlier generations read as `static-table-v1` / `project-all-v0`. |
| 14 | `canonical_rule_revisions` | Adds append-only canonical rule revision snapshots with provenance, validity, and review state, plus content-free `rule_revision_append` audit events. Approved revisions are projected into `context_items`/FTS as reserved `rule_revision` rows and filtered by one shared effective-version predicate. |

## Tables

### `context_items`

One row per canonical `ContextItem`. `id` is the stable canonical identifier;
`content_hash` supports duplicate detection within a compatible scope.

| Column group | Fields | Meaning |
| --- | --- | --- |
| Identity and content | `id`, `kind`, `content`, `content_hash` | Item type and normalized, redacted content. |
| Scope | `project_id`, `team_id`, `session_id`, `branch_id`, `agent_id`, `task_id`, `attempt_id` | Project-to-attempt visibility hierarchy; nullable children indicate a wider shared scope. |
| Trust and selection | `authority`, `trust_level`, `priority`, `must_keep`, `pinned`, `confidence` | Rendering authority boundary and deterministic retrieval/selection inputs. |
| Provenance | `source_json`, `evidence_json`, `tags_json`, `metadata_json` | Source reference, evidence links, tags, and extensible metadata. |
| Temporal lifecycle | `created_at`, `updated_at`, `valid_from`, `valid_until`, `expires_at`, `superseded_by` | Recency, validity window, expiry, and replacement relationship. |
| Vector lifecycle | `embedding_state`, `embedding_model` | Status written by the retired chromem index; no longer updated. Semantic coverage lives in the embedding projection tables. Canonical content is never deleted on model migration. |

Timestamps are UTC Unix milliseconds. Retrieval excludes superseded, expired,
not-yet-valid, and no-longer-valid records unless an explicit maintenance query
asks otherwise.

### `context_edges`

Directed provenance and lifecycle relations: `from_id`, `relation`, `to_id`,
JSON metadata, and creation time. The composite primary key prevents duplicate
edges. Supersession writes a `supersedes` edge in addition to setting
`context_items.superseded_by`.

### `context_events`

Append-only mutation audit log: monotonic `sequence`, event type, optional item
ID, scope JSON, payload JSON, and creation time. `Revision()` returns the
highest sequence for cache invalidation and observability.

### `canonical_rule_revisions`

One row per immutable canonical rule snapshot. `revision_id` is an opaque
`rev-` identifier hashed from the project, rule key, ordinal, predecessor,
content hash, and a random nonce; it is not deterministic and not a
`context_items.id`. Each project-local rule key forms a linear chain: `ordinal`
starts at 1, `supersedes_revision_id` is null only for that first row, a unique
index permits at most one successor per revision, and
`(project_id, rule_key, ordinal)` is unique.

A row records its scope (`project_id` through `attempt_id`), redacted `content`
and `content_hash`, `source_json`, `evidence_json`, the validity and expiry
window, and the review state: `review_status` is `pending`, `approved`, or
`rejected`, with `reviewed_by` and `reviewed_at` present only for a decided
state. The table has no update path. Triggers reject `UPDATE` and `DELETE`,
including changes to review state, so a decision is recorded by appending a
superseding revision. The same transaction writes a `rule_revision_append`
event carrying the revision ID, rule key, ordinal, predecessor, content hash,
and review status; it embeds neither rule content nor the source or evidence
payloads.

Pending and rejected revisions stay solely in `canonical_rule_revisions` and are
never mirrored into `context_items`, FTS, semantic inventories, or projections.
Approved revisions are projected in the same transaction into `context_items`
and `context_items_fts` with reserved source type `rule_revision` (refusing
generic append, confirm, bind, reject, retire, and supersede mutations). Any
earlier active revision rows for the same `(project_id, rule_key)` are marked
`superseded_by` with a `supersedes` edge and never deleted, so historical
replay via `Get`, `GetScoped`, `GetRuleRevisionScoped`, and `ListRuleRevisions`
keeps returning the original snapshot.

All runtime read, search, lexical, semantic-inventory, LTM projection, and
promotion paths share one effective-version predicate (`effectiveRuleRevisionSQL`):
a rule revision is effective only when it belongs to the same project, has
`review_status = 'approved'`, has no newer approved revision for the same
`(project_id, rule_key)`, and lies within its `[valid_from, valid_until)` and
`expires_at` window at `EvaluationTime(ctx)`. `AppendRuleRevision`,
`GetRuleRevisionScoped`, `HeadRuleRevision`, `EffectiveRuleRevision`,
`CheckRuleRevisionEffective`, `ListRuleRevisions`, and `RollbackRuleRevision`
are the revision API; a read-only store older than migration 14 reports
`ErrRuleRevisionsUnavailable` for revision queries. `HeadRuleRevision` returns
the scoped highest-ordinal write head (metadata by default, including pending
or rejected tails and without `ListRuleRevisions`'s oldest-100 cap) so a writer
that receives `ErrRuleRevisionConflict` can inspect the current head and
explicitly resubmit without parsing error text or auto-rebasing.
`RollbackRuleRevision` restores an earlier approved, in-window ancestor by
appending a new explicitly approved revision on top of the expected head; it
copies kind, content, evidence, and validity, links the target via
`SourceRef{Type: "rollback", Ref: target_revision_id}`, assigns a fresh
`revision_id`, and preserves all earlier rows, provenance, evidence, and audit
events. An existing store with applied migrations is copied to
`context.sqlite.bak-*` before migration 14 is applied.

### `context_items_fts`

FTS5 lexical projection with unindexed canonical `id` plus searchable `content`,
`kind`, and `tags`. Normal appends and expiry deletion update it transactionally.
`Repository.RebuildLexical` and `hufu context rebuild` recreate it from
`context_items` if repair is required; rebuilding does not modify canonical rows.

### Semantic embedding projection tables

`context_embedding_generations` records immutable model identity, the
inventory policy it covers, the canonical revision of its inventory snapshot,
the inventory digest, expected entries (vector rows plus exclusions), the
vector row count, and a `building`, `active`, `superseded`, or `failed`
lifecycle. A partial unique index permits only one active generation for each
`(project_id, model_id, model_revision, inventory_policy)` tuple.
`identity_scheme` states what the hash columns attest: for `static-table-v1`
the manifest, table, and tokenizer hashes of verified local files; for
`ollama-encoder-v1` `model_hash` is the Ollama model digest, `model_revision`
is the encoder profile fingerprint (digest, dimensions, document prefix,
normalization, input limit, adapter version), and the table and tokenizer
hashes are empty. A reused model ID/revision with different bytes is refused.

Inventory policies: `project-all-v0` covers every project row (the original
static-table behavior); `retrievable-v1` covers candidate or confirmed rows
that are not superseded, in every scope of the project. Scope, lifecycle,
expiry, and activation are still enforced per request by the canonical
iterator, never by the projection.

`context_embedding_exclusions` records items a generation deliberately leaves
without a vector, with their content hash and a reason (`oversize` when the
input exceeds the encoder limit, `empty`). An excluded item with an unchanged
hash counts as covered.

`context_embeddings` stores little-endian float32 vectors by generation and
canonical context item. Both generation and item foreign keys cascade on
delete. Projection writes never append `context_events`, so semantic rebuilds
do not advance the canonical revision. Readers may load only an active,
fully-validated generation; building and failed rows are never query input.

Freshness is per item: a query uses the active generation only when every
authorized candidate has a vector or exclusion for its current content hash;
otherwise that request falls back to exact and lexical retrieval
(`projection_incomplete`). Canonical writes outside the candidate set never
invalidate the index. Refreshes are incremental: unchanged entries are copied
forward and only new or edited items are embedded. Generation activation uses
an immediate SQLite transaction to revalidate entry count, vector shape, and
the bytewise-sorted entry digest before swapping the active generation; it
does not require the global canonical revision to be unchanged, but it never
lets a generation built from an older inventory snapshot replace a newer
active one. Equivalent concurrent builders reuse one winner. Cleanup retains the active generation and the two newest
superseded generations, and removes building or failed generations only after
their 24-hour recovery window.

### Promotion tables

`promotion_proposals` stores the scoped draft, target-relative path, target base hash, metrics snapshot, and review status. `generated_draft_hash` is the draft hash at creation and never changes on edit; it is empty for proposals created before migration 10, whose edit state is unknown. Read-only opens never migrate, so readers of a store older than migration 10 treat the column as empty. `promotion_sources` preserves each source context ID, content hash, and aggregate revision without modifying or superseding the source. `promotion_event_outbox` transactionally records content-free lifecycle events; promotion commands deliver pending rows to the hash-chained event store and then mark them delivered. Proposed or rejected drafts are not runtime context inputs.

### Consolidation table

`consolidation_proposals` stores one reviewable merge of two or more sources: the project and team, the candidate context item, the sorted source IDs, each source's content hash and experience-aggregate revision frozen at proposal time, the status, a reason, and timestamps. Statuses are `proposed`, `approved`, `rejected`, `stale`, and the legacy read-only `failed`; `stale` needs no migration because the column has no CHECK constraint. Creating a proposal writes the candidate (source type `consolidation_proposal`, lifecycle `candidate`), its `derived_from` edges, the proposal row, and a content-free `consolidation_proposed` event in one transaction; approval and rejection each change the candidate and the proposal together and record `consolidation_approved` or `consolidation_rejected`. The `consolidation_proposal` source type is reserved: generic append, upsert, bind, confirm, and lifecycle methods refuse it, and deduplication never rewrites such a row's source. When a source is superseded, the same transaction marks every proposed or approved proposal that uses it `stale` (reason code in `reason`, a `consolidation_stale` event) and returns an approved candidate to `candidate` lifecycle so it leaves every confirmed-only read path; the demotion repeats for consolidations built on that candidate. Failures without a write event (expiry, validity windows, open conflicts) are reported by `hufu context doctor --consolidation`, which only reads.

### Memory conflict table

`context_pair_judgments` records one model judgment per pair of existing persistent context items in the same project, team, and agent scope: the two item IDs (bytewise ordered), their content hashes at judgment time, the verdict (`contradicts`, `compatible`, `duplicate`, `refines`, or `undetermined` for invalid judge output), the judge policy version and model, a redacted rationale of at most 512 runes, and review state. Only contradictions are `open` or `dismissed`; every other verdict is `not_applicable` and acts as a cache so a pair is not judged twice. The table stores relations and review state, never knowledge content, and has no foreign key because expired items may be deleted. Whether a conflict is currently open is derived at read time: dismissed, an outdated judge version, a superseded item (`resolved_by_supersede`), and a deleted, expired, or changed item all stop it from counting. `memory_conflict_detected` and `memory_conflict_dismissed` lifecycle events use the promotion outbox. Read-only opens of a store older than migration 11 report conflicts as unavailable.

## Indexes

| Index | Columns | Query served |
| --- | --- | --- |
| `idx_context_scope` | project/team/session/agent/task | Scope-filtered collection and retrieval. |
| `idx_context_kind` | project/kind | Kind collection. |
| `idx_context_created` | project/created descending | Recent context selection. |
| `idx_context_hash` | project/content hash | Duplicate detection. |
| `idx_context_validity` | project/valid-until/expires-at | Validity and expiry filtering. |
| `idx_context_events_type` | event type | Event/revision inspection. |
| `idx_context_embedding_generations_active_policy` | project/model/revision/inventory policy for active rows | Enforces one active semantic generation per inventory policy. |
| `idx_context_embeddings_item` | canonical item ID | Cascade inspection and projection maintenance. |

## Operational checks

Run `hufu context rebuild --workspace <workspace>` to rebuild FTS5, or add
`--vector --project <project>` to also refresh the project's semantic
generation with the `semantic-retrieval` encoder, embedding only new or edited
items (see [semantic retrieval](semantic-retrieval.md#querying-from-the-command-line)).
The retired chromem index in `<workspace>/context-vectors` is no longer read
and may be deleted. Use `hufu context query`, `list`, `show`,
`candidates`, `history`, `confirm`, `reject`, and `supersede` for lifecycle
inspection and explicit maintenance; `confirm` and `reject` refuse
consolidation candidates, which are reviewed with
`hufu context consolidation approve|reject`. To upgrade a legacy chromem long-term memory store, first
run `hufu context migrate-memory --workspace <workspace> --project <project>
--legacy-project <old-project>` for its count/checksum dry run, then repeat
with `--apply`; the destination database is backed up before mutation.
`migrate-memory` is deprecated and will be removed with chromem support (see
[the deprecation record](../deprecations/legacy-memory-store.md)). These
commands never make Markdown or vector documents authoritative. The migration,
projection, FTS rebuild, and redaction tests in `internal/context` provide the
automated schema contract.
