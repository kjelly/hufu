# Hufu Outcome-driven Memory（L3／L4）實作規格

> Status: active
> Authority: normative
> Verified-Commit: `6ab9951`
> Supersedes: the HF-MEM3 migration plans in `archive/implementation-plans/`
> Superseded-By: —

此文件是 L3/L4 的 runtime contract 與 rollout 驗收基準；不是要求重新
建立 canonical memory store 的 implementation plan。

> 基準程式碼：`6ab9951`（目前工作樹；歷史基準 `c9cb0a8...` 僅供追溯）
>
> 文件性質：依目前程式碼整理的規範與剩餘 rollout 邊界，不重做已完成的 HF-MEM3 canonical memory cutover。
>
> 核心原則：`RunEvent` 保存執行與使用結果的原始事實，`ContextItem` 保存可供模型使用的知識，experience aggregate 只是可由事件重建的排序投影。

## 1. 目標與完成定義

本計畫讓 Hufu 從「可保存、召回、審核記憶」進一步具備下列能力：

| 等級 | 完成能力 | 明確不包含 |
| --- | --- | --- |
| L3：outcome-driven reinforcement | 只有實際採用且具可歸因 outcome 的記憶會影響 utility、排序與 lifecycle；每次變動都可 replay、解釋與稽核 | 不修改模型權重；不因 retrieval、文字相似或 agent 自評就直接加分 |
| L4：consolidation and policy optimization | 從多筆已驗證經驗提出一般化 ContextItem、memory policy 或 Skill 候選，經固定 benchmark、review、promotion 與 rollback gate 後採用 | 不讓 agent 直接修改 production policy、發布 Skill、合併 PR 或對有副作用任務做線上探索 |

L3 完成點是 `HF-MEM4-005`；L4 完成點是 `HF-MEM4-008`。

## 2. 已驗證的程式碼現況

以下是本計畫的起點，不列為待實作功能：

| 能力 | 現況與 owner | 本計畫處置 |
| --- | --- | --- |
| Canonical store | `internal/context` 的 `context.sqlite` 已是 coordinator 建立時的必要元件 | 沿用；不新增第二套 LTM 或 experience DB |
| Canonical prompt path | normal DAG worker、direct-agent、coordinator 都由 `ContextCompiler` 產生 model-visible prompt | 沿用；不再設計 legacy/shadow/canonical mode |
| Stable memory identity | compiler 已把 canonical item render 為 `<!-- hufu-context ... id=context:<id> -->` | 沿用 `ContextItem.ID`，新增 retrieval manifest 綁定，不另造 ExperienceID |
| Shared/private lifecycle | shared/private、session/persistent、candidate/confirmed/rejected、superseded/expired 的隔離及 promotion gate 已存在 | reinforcement 只能在既有 lifecycle API 上提出 transition，不能直接改 row |
| Retrieval | private worker memory 已使用 `HybridRetrieve`；shared canonical bundle 仍以 projection query 取回，再由 compiler 排序與 token budget 篩選 | L3 將 shared persistent recall 收斂到 query-based retrieval；先 shadow，後 opt-in |
| Typed result | `TaskResult` 已有 evidence、commands、verification、decisions、findings、risks、receipt IDs | 擴充 `MemoryUses`，不要求 agent 額外呼叫另一個 attribution tool |
| Execution truth | hash-chained `RunEvent` 已有 run/session/branch/task/attempt/actor/payload/idempotency key | 作 outcome ledger；不把 aggregate 當原始事實 |
| Event durability | `EventStore.Append()` 在 write 後呼叫 `Sync()`，但目前忽略 `Sync()` 錯誤 | `HF-MEM4-000` 先修復，否則 learning evidence 不能宣稱 durable |
| Idempotency | task transition由 coordinator 記憶 key；`EventStore` 本身不保證所有 key 唯一 | 新 memory events 必須走通用 `emitEventOnce`，reducer 仍以 processed key 防重 |
| Maintenance CLI | 已有 `hufu context query/list/show/candidates/history/consolidate/explain/confirm/reject/supersede/repair/rebuild` | 擴充 `hufu context`；不新增重疊的 `hufu memory` namespace |
| Experiment | `internal/improve` 已有 immutable baseline/candidate snapshot、benchmark、compare gate 與 human-review eligibility | 擴充 memory metrics/gates；不重建 experiment framework |

已知註解債務也要在第一批 PR 修正：`internal/context/model.go` 與 `Coordinator.contextRepo` 仍有「shadow store／never read by prompt assembly」的歷史註解，與目前 authoritative read path 不符。

## 3. 不可破壞的 runtime invariant

1. `RunEvent`、Todo transition、typed `TaskResult`、receipt、verification、acceptance 與 rollback 才能證明執行結果；模型文字不能。
2. `ContextItem` 是 knowledge truth；aggregate、Markdown、FTS、vector 與報表皆為可重建 projection/index。
3. Retrieved 不等於 used。只被選入 prompt 的 item 只能增加 exposure。
4. Used 不等於 causal。未知原因的成功或失敗不可完整歸功／歸咎於 memory。
5. 每個 outcome signal 的總 credit 有上限，不能因一次任務引用十筆 memory 而產生十倍 reward。
6. candidate、rejected、superseded、expired item 不得因 aggregate 高分重新進入 runtime recall。
7. reinforcement 不得繞過 scope、authority、trust、branch lineage、unattended policy 或 `CompletionGate`。
8. replay、resume、retry、fast-path upgrade、direct-agent 與 normal DAG 對同一 observation 必須得到相同 aggregate。
9. side effect 已完成後，learning/reducer 修復不得重跑 worker、tool、acceptance 或 rollback；只能重播事件與重建 projection。
10. telemetry/event payload 只保存 ID、reason code、score、policy version 與 opaque evidence ref；不得保存 memory content、prompt、tool arguments、secret 或完整輸出。

## 4. 目標資料流

```text
ContextItem (confirmed + scope-authorized)
             │
             ▼
Retrieval / compiler selection
  retrieval_id + selected ContextItem IDs + score components + policy version
             │
             ▼
Attempt-scoped MemoryInjectionManifest
             │
             ▼
TaskResult.MemoryUses
  applied / consulted / rejected
             │
             ▼
Objective runtime signals
  task transition / verification / skeptic / acceptance / retry / rollback
             │
             ▼
RunEvent memory_* events (append-only source truth)
             │
             ▼
Experience reducer (idempotent replay)
             │
             ▼
context.sqlite experience aggregate projection
             │
             ├── explain / outcomes / improve metrics
             └── second-stage reranker（shadow → active）
```

## 5. Canonical contracts

### 5.1 MemoryInjectionManifest

manifest 由 runtime 建立，agent 不可自行提供或修改：

```go
type MemoryInjectionManifest struct {
    RetrievalID  string
    RunID        string
    TaskID       string
    Attempt      int
    Agent        string
    PolicyVersion string
    Items        []MemoryInjectionItem
    Semantic     *SemanticRetrievalIdentity
    Fingerprint  string
    CreatedAt    time.Time
}

type MemoryInjectionItem struct {
    ContextItemID string
    Source        string // shared_session, shared_persistent, worker_session, worker_persistent
    Rank          int
    BaseScore     float64
    FinalScore    float64
    ScoreParts    MemoryScoreParts
}
```

要求：

- manifest 只包含實際進入 `CompiledContext.IncludedItems` 的 canonical IDs；omitted item 不算 exposure。
- normal DAG、direct-agent 必須建立 manifest；coordinator context 先只記 exposure，不做 credit assignment。
- retry 若重用完全相同 prompt，沿用 retrieval ID，但每個 attempt 仍發出獨立、具 idempotency key 的 exposure event。
- manifest fingerprint 必須涵蓋有序 item IDs、policy version、task、agent 與 run；不得涵蓋原文。
- manifest 要綁定 attempt execution receipt，不能只存在記憶體；crash-resume 後仍可驗證 `MemoryUses`。
- `Semantic` 只有 active semantic retrieval 可以設定；off 與 shadow 維持 `nil`，因此既有 JSON bytes 與 fingerprint input 不變。非 nil identity 只記 model/generation/source revision、固定 retrieval policy 與 typed fallback，不含 query、content、item ID、vector 或 raw error。
- active identity 必須以相同內容傳播到 `ContextInjectionManifest`、session checkpoint、event replay 與 execution receipt；已完成 task 的 resume 只讀取既有 identity，不重新 retrieval 或重播 side effect。production coordinator 目前仍使用 nil semantic searcher，這個 contract 只提供內部 seam。

### 5.2 TaskResult.MemoryUses

```go
type MemoryUseRef struct {
    RetrievalID  string  `json:"retrieval_id"`
    ContextItemID string `json:"context_item_id"`
    Disposition  string  `json:"disposition"` // applied, consulted, rejected
    ReasonCode   string  `json:"reason_code,omitempty"`
    Confidence   float64 `json:"confidence"`
}

type TaskResult struct {
    // existing fields...
    MemoryUses []MemoryUseRef `json:"memory_uses,omitempty"`
}
```

runtime validation：

- `RetrievalID` 與 `ContextItemID` 必須存在於該 task/attempt 的 injection manifest。worker prompt 只以 `<!-- hufu-context ... id=context:<id> -->` 標出 item，從不顯示 runtime-owned retrieval ID；因此 `retrieval_id` 為選填，省略時 runtime 綁定該 attempt 的 manifest，`context_item_id` 接受帶 `context:` 前綴的寫法。提供了但不相符的 `retrieval_id` 仍 fail closed。
- memory learning 為 `off` 時沒有 manifest 可綁定，`memory_uses` 會被丟棄，而不是讓整個 result 被退回。
- 同一 item 只能出現一次；disposition 必須是 enum；confidence 必須在 `[0,1]`。
- `applied` 表示做法或判斷實際影響執行；`consulted` 只記觀察；`rejected` 表示 agent 判定不適用或衝突。
- 未回報的 injected item 視為 exposure only，不推測 applied。
- free-text fallback 不產生 applied attribution。
- strict/`submit_result` path 若有 memory 注入，schema 必須公開 `memory_uses`；空陣列合法，避免逼 agent 虛構採用。
- learning 開啟且 worker prompt 含 `context:<id>` 記錄時，compiler 另加一段 normative 的 `memory_use_reporting` 說明：哪些 marker 是記憶、`applied`／`consulted`／`rejected` 各代表什麼，並提醒沒用到就留空、不要列沒讀過的記錄。只靠 schema 欄位描述時，worker 即使照記憶做事也從不回報。
- runtime-owned manifest、receipt、outcome 與 causal confidence 不可由 model input 覆寫。

### 5.3 RunEvent payload

新增事件：

```text
memory_retrieved
memory_usage_recorded
memory_outcome_recorded
memory_aggregate_rebuilt
memory_policy_evaluated
memory_consolidation_proposed
```

不另建 `memory_status_changed` 真相；candidate/confirmed/rejected/superseded 仍由既有 context lifecycle event 表示。

所有新事件使用同一 metadata envelope；不適用的欄位省略，不得填入假 ID：

```text
schema_version
retrieval_id（retrieval/usage/outcome event）
occurrence_id（usage/outcome event；見 §5.4）
context_item_id（逐 item event）
run_id / task_id / attempt / branch_id / actor
policy_version
reason_code
evidence_ref（opaque ID）
idempotency_key
```

retrieval／usage／outcome 的唯一鍵格式：

```text
memory:<signal>:<run_id>:<task_id>:<attempt>:<retrieval_id>:<context_item_id>
```

### 5.4 Outcome 與 attribution 規則

| Signal | 是否更新 utility | 初始 evidence weight |
| --- | ---: | ---: |
| injected/retrieved | 否，只增加 exposure | 0 |
| consulted | 否，只增加 consulted count | 0 |
| rejected，無客觀證據 | 否，只記 reason | 0 |
| applied + task terminal success，無 verification | 可記弱正向 | 0.2 |
| applied + objective verification passed | 正向 | 1.0 |
| applied + skeptic passed | 正向附加訊號 | 0.8 |
| applied + run acceptance passed | 正向；每個 task 的總 credit 仍受上限限制 | 1.0 |
| task failed，但 failure class 與 memory 無確定關係 | 否 | 0 |
| applied + objective verification failure + deterministic action match | 負向 | 1.0 |
| rollback，且 receipt 能證明採用的 action 造成失敗 | 負向 | 1.0 |
| agent 自稱 memory 有害，無 objective evidence | 只記 observation | 0.2，且不可單獨觸發 rejected |

有效權重：

```text
effective_weight = evidence_weight × attribution_confidence × causal_confidence
```

V1 的保守限制：

- positive attribution 可由 explicit `applied` + objective pass 建立。
- negative attribution 必須同時有 explicit `applied`、objective failure 與 deterministic action/evidence match；缺一即 `causal_confidence=unknown`，不扣 utility。
- V1 的 deterministic action match 僅接受 confirmed procedural item 的 `metadata["action_fingerprint"]`，且必須等於 runtime 從 typed `CommandResult`／`ExecutionReceipt` 正規化出的 fingerprint；未帶 fingerprint 的既有 item 不做自動負向歸因。
- agent prose similarity 不能建立 action match。
- 每個 outcome signal 的 `sum(effective_weight)` 上限為 `1.0`，依各 item attribution confidence 正規化分配。上限以 task occurrence 為範圍：只累計這個 todo 自己 manifest 的 retrieval 已記錄的 credit。workspace event log 跨 run 保留，而 todo ID 每次 fresh run 都從 `1` 開始，所以不能只用 todo ID 比對。
- 若已記錄 credit 的事件查詢失敗，不得將未知額度當成 0；本次 outcome 不寫入，並持久化 `manual_review_required` learning gap。因尚未算出安全權重，此 gap 沒有可自動重播的事件。後續 append 可能自行恢復 EventStore，不能拿寫入失敗當成讀取失敗時的安全保證。
- `verification_passed` 只有在 `effective_weight > 0` 時才增加 `VerifiedSupportCount`；被上限壓成 0 的重複 pass 不算支持。
- `IndependentTaskCount` 計算 distinct task occurrence。usage／outcome event payload 帶 `occurrence_id`，由 todo 第一個 memory manifest 的 run ID 加 todo ID 組成，跨 retry 與 resume 不變、跨 run 不同；沒有 `occurrence_id` 的舊 event 仍以 todo ID 計。
- terminal transition 在 `CommitTaskTransition` 提交時就記錄 outcome（learning 為 `off` 時略過）；checkpoint 重訪同一 task 時以相同 idempotency key 去重。
- **強證據（strong evidence）**：只有重新驗證過 item 的 observation 才算——`verification_passed` 或 run `acceptance_passed` 且 `effective_weight > 0`，或 `causal_confidence > 0` 的負向 outcome（objective verification failure、可歸因的 rollback）。retrieval、consulted／applied 回報、沒有 verifier 的 terminal success、`retry_rescued`、skeptic 的模型投票都不算。強證據推進 `LastStrongEvidenceAt`；`LastObservedAt` 則任何 observation 都會推進，只用於診斷。

### 5.5 Aggregate projection

不保存單一不可重算 reward。`context.sqlite` 新增可重建 projection tables：

```text
experience_aggregates
experience_processed_events
memory_policy_versions
consolidation_proposals       # HF-MEM4-006 才加入
```

`experience_aggregates` 最少欄位：

```go
type ExperienceAggregate struct {
    ContextItemID          string
    PolicyVersion          string
    PositiveWeight         float64
    NegativeWeight         float64
    ExposureCount          int
    ConsultedCount         int
    AppliedCount           int
    RejectedCount          int
    VerifiedSupportCount   int
    CausalFailureCount     int
    IndependentTaskCount   int
    IndependentProjectCount int
    UtilityLowerBound      float64
    LastObservedAt         time.Time
    LastStrongEvidenceAt   time.Time // zero：沒有紀錄
    Revision               int64
}
```

知識狀態的 `stale` 從 `LastStrongEvidenceAt` 起算：已達支持門檻、但最後一次強證據早於 `memory-learning.stale-after` 的 item 是 `stale`，即使它天天被 retrieval。migration 12 之前建立的 row 這個時間是 0（未知），在 `hufu context rebuild --aggregates` 之前維持 `assumed`，不從 `LastObservedAt` 推測。promotion 與 consolidation 也要求每個來源的最後一次強證據在 stale-after 內（`context.StrongEvidenceFresh`；沒有紀錄視為不新鮮）：promotion analyze 排除並回報 `strong_evidence_stale`，approve／apply 把 proposal 設為 `stale`；consolidation 的建立、核准、`show`、doctor 與 improve handoff 以 reason `strong_evidence_stale` 拒絕或回報。排序的 freshness 仍看 item 內容的更新時間，不受這兩個時間影響。

projection 以毫秒保存時間；reducer 也以毫秒計算，所以 `inspect replay` 的 in-memory 重算與 SQLite 一致（event timestamp 帶奈秒）。

`experience_processed_events.idempotency_key` 是 reducer 防重依據。aggregate 必須能在清空後從 event journal（`runtime.sqlite` 的 `events` table）完整重建；不得依賴 execution telemetry；`hufu improve` 的 metadata report 會在同一次讀取 event store 時另外推導 execution 列（`execution-events.jsonl` 已不再寫入）。

run-end 的 AutoExtractLTM 把 session 記錄升級成 persistent 時，會建立一筆新 ID 的記錄，並以 `context_item` evidence 指回來源。evidence 以 task 看到的 ID 為 key，所以升級後的記錄會承接來源的 evidence（experience lineage）：

- lineage 從 canonical row 推導（confirmed、persistent、source `shared_memory_candidate`/`AutoExtractLTM`、cite 同一 project 中存在的 `context_item`），不另存一份。
- 承接的是來源每筆 observation 的副本，key 為原 key 加上 `\x1finherited\x1f<target>`，task occurrence 不變，所以 independent task 數不會膨脹。
- run 被 accept、candidate 被確認時補上來源既有的 evidence；之後來源再有 evidence，reducer 也同步給 target。`hufu context rebuild --aggregates`、replay check 與 `context doctor --learning` 用同一套 replay，所以舊資料重建一次就能補齊。
- `hufu context learning` 的總數不計已升級的來源，避免同一筆 evidence 算兩次。

Utility 採 weighted Beta posterior 的保守下界：

```text
alpha = prior_alpha + positive_weight
beta  = prior_beta  + negative_weight
utility = Beta(alpha, beta) 的第 10 百分位
```

同分 tie-break 固定為：base relevance、scope distance、priority、confidence、updated_at、ContextItem ID，確保 replay 與 benchmark deterministic。

## 6. Runtime 設定與 rollout

新增 team-level config，預設完全不改排序：

```yaml
memory-learning:
  mode: off                # off | observe | shadow | active
  policy-version: memory-policy-v1
  prior-alpha: 1.0
  prior-beta: 1.0
  utility-percentile: 0.10
  max-credit-per-signal: 1.0
  min-confirmed-support: 2
  min-independent-tasks: 2
  max-harm-rate: 0.0
```

模式語意：

| mode | 行為 |
| --- | --- |
| `off` | 不建立 manifest，不發 memory observation event，不計 aggregate |
| `observe` | 建 manifest、驗證 `MemoryUses`、寫 events/aggregate，但不計算新 ranking |
| `shadow` | 同時計算 base 與 reinforced ranking，保存差異，不改 prompt selection |
| `active` | reinforced ranking 可改變 prompt selection；仍受 lifecycle/scope/authority/token budget gate |

生效的 policy：已 adopt 的 policy（`hufu improve` memory-policy 流程，記錄在 `memory_policy_versions`）優先；沒有 adopt 時採用 team config；兩者都沒有時為 default（`off`）。`active` 會改變 prompt selection，必須經過 adopt；只在 team config 設 `active` 時以 `shadow` 執行並記錄警告。第一版不增加 CLI flag，以 team config 降低 surface area。`hufu context explain-memory` 與 `ranking-replay` 不載入 team config，沒有 adopt 時顯示 `mode_source: default`；此時 mode 最多是 `shadow`，選擇結果仍與它們重算的 base ranking 一致。`hufu context learning` 會載入 team config，並與 runtime 共用同一規則（`agent.UnadoptedMemoryLearningPolicy`）顯示 `effective`；沒有 adopt 時，`effective` 就是 team config 的 mode（`active` 顯示為 `shadow`）。

fresh session（`fresh-session`／`fresh-verification` profile 或 `--new`）一律不讀前一個 session 的 archive：conversation history、session context summary、fresh start 寫進新 session scope 的前一個 session 摘要（source type `session_archive`）、legacy `stm.md`／`ltm-<team>.md` 與 vector memory store。其餘 canonical context 不在此列，因為 fresh start 建立新的 session scope，shared session 其餘項目都屬於本次 session，shared persistent 只含 confirmed 的跨 session 知識。mode 為 `off` 時 fresh session 也不讀 canonical context；mode 不是 `off` 時會讀，否則學習無從開始。同樣地，mode 不是 `off` 時，fresh session 會把本次 run 的 typed findings、decisions 與 verification failure 寫入本次 session；run 被 accept 後，既有的 AutoExtractLTM 與確認流程才把它們變成 persistent 知識，下一個 fresh session 才讀得到。因此對 fresh session 的 team 而言，從 `off` 改成 `observe` 會開始累積並注入 persistent 知識；`observe` 與 `shadow` 之間仍不改變選擇。

verify phase 的 task 只會收到明確以 `activation.phases` 啟用 verify 的記憶（`EvaluateContextEligibility`），一般歷史記憶一律不進入，讓驗證不受過去結論影響。自動抽取的 persistent 知識沒有 activation，所以 LLM worker 全部在 verify phase 的 team（例如 hufu-code-review）開啟 learning 只會累積沒有人讀的知識；learning 應開在有 execute phase worker 的 team（例如 hufu-dev）。不要為了讓這類 team 學習而替抽取的知識自動加上 verify activation，那會拆掉驗證獨立性。

## 7. 工作包與 PR 拆分

### HF-MEM4-000 — Baseline、durability 與契約測試

**Priority：P0；行為改動前置。**

修改面：

- `internal/team/event_store.go`
- `internal/team/coordinator_eventstore.go`
- `internal/context/model.go`
- `internal/team/coordinator.go`
- 對應 tests

工作：

1. `EventStore.Append()` 必須回傳 `Sync()` 錯誤，不可靜默成功。
2. sync 結果不確定時將 store 標記 degraded；後續 append 前先 reopen/rescan hash chain，不可在未知 last hash 上繼續。
3. 新增通用 `emitEventOnce(idempotencyKey, ...)`，啟動時由既有 events hydrate；memory events 禁止各自維護另一個防重 map。
4. event append 失敗不回滾已完成 task，也不重跑 side effect；改記 learning gap、dual-write failure 與 pending reducer repair。
5. 修正 canonical/shadow 過時註解。
6. 建立本文件第 10 節前六項 failing contract tests。

驗收：sync failure 可被測試注入且不被吞掉；reopen 後 hash chain 有效；同 key 不產生第二筆事件。

### HF-MEM4-001 — Retrieval manifest 與 exposure telemetry

**Priority：P0；只觀察，不改 ranking。依賴 000。**

修改面：

- `internal/team/context_compiler.go`
- `internal/team/worker_memory.go`
- `internal/team/coordinator_task_run.go`
- `internal/team/coordinator_run.go`
- `internal/team/status.go`
- `internal/team/session.go`／receipt persistence

工作：

1. `CompiledContext` 保留每個 canonical included item 的 base score/source/rank。
2. normal DAG 與 direct-agent 在 model call 前建立 attempt-scoped manifest。
3. worker private recall trace 與 shared canonical items 合併為同一 manifest，不可重複 ID。
4. `memory_retrieved` 逐 item 發 event，只保存 metadata。
5. manifest 隨 receipt/session checkpoint 持久化並可在 resume/replay 還原。
6. coordinator、sidecar、judge、skeptic 先只計 exposure；本 PR 不做 usage attribution。

驗收：同一 prompt 重試與 crash-resume 不重複 exposure；未進 token budget 的 item 不算 retrieved。

### HF-MEM4-002 — TaskResult attribution 與 runtime validation

**Priority：P0。依賴 001。**

修改面：

- `internal/team/task_result.go`
- `internal/team/coordinator_tools_result.go`
- `internal/team/coordinator_step_receipts.go`
- `internal/team/event_reducers.go`
- task/session/report projection tests

工作：

1. 加入 `MemoryUseRef` 與 `TaskResult.MemoryUses`。
2. 更新 `submit_result` JSON schema、parser、validation、format/context projection。
3. 僅接受 manifest 中的 ID；拒絕跨 task、跨 attempt、跨 worker 或 lifecycle 已失效的 claim。
4. 將 validated claim 寫入 typed result/receipt，發 `memory_usage_recorded`。
5. free-text path 明確標記 attribution unavailable，不做語意猜測。
6. event/session replay 必須完整還原 `MemoryUses`。

驗收：偽造 ID、重複 ID、錯誤 retrieval ID 與越權 scope 均 fail closed；空陣列不影響既有 worker。

### HF-MEM4-003 — Outcome reducer 與 aggregate rebuild

**Priority：P0；完成後仍不改 retrieval。依賴 002。**

修改面：

- `internal/team/memory_outcome.go`（新增，runtime signal mapping）
- `internal/team/event_reducers.go`
- `internal/context/experience.go`（新增 projection model/repository operations）
- `internal/context/sqlite_repository.go`（append-only migration）
- completion、verification、skeptic、rollback call sites

工作：

1. 在 task terminal、verification、skeptic、completion gate、acceptance、retry rescue、rollback 後發 `memory_outcome_recorded`。
2. 以 structured failure class、verification result、receipt 與 manifest 計算 attribution/causal confidence；禁止文字相似 fallback。
3. reducer 以 processed idempotency key 原子更新 aggregate。
4. 提供 `RebuildExperienceAggregates(events []RunEvent)`；先建新 projection，再 transaction swap，失敗保留舊 projection。
5. aggregate failure 不改 task outcome；留下可重播錯誤與 degraded learning 狀態。
6. secret redaction、workspace scope、branch/run/task identity 必須測試。

驗收：同 events replay N 次結果相同；刪除 aggregate 後可完全重建；未知失敗不扣分。

### HF-MEM4-004 — Reinforced reranker 與 lifecycle policy

**Priority：P1。依賴 003。**

修改面：

- `internal/context/retrieval.go`
- `internal/team/context_shadow.go`
- `internal/team/context_compiler.go`
- `internal/team/worker_memory.go`
- config parse/validation

工作：

1. shared persistent memory 由「全量 projection + compiler budget」改為依目前 goal 的 `HybridRetrieve`；shared session operational context 維持 projection query。
2. base relevance 仍由 exact/lexical/vector/RRF/MMR 負責；utility 只做第二階段 rerank。
3. `shadow` 保存 base/new rank、score parts、selected IDs 與 policy version，不保存內容。
4. `active` 才改變 selection；低 relevance 不得被高 utility 反轉。
5. lifecycle 建議由 deterministic policy 產生 proposal，再走既有 confirm/reject/supersede API；不得直接 SQL update。

V1 score：

```text
final_score =
    base_relevance
  × applicability
  × (0.75 + 0.50 × utility_lower_bound)
  × freshness
  × trust_factor
  - harmful_use_penalty
  - stale_environment_penalty
```

驗收：observe/shadow 的 model-visible prompt 與 base 完全一致；active 下正向 evidence 可提升相近 item，高 utility 無關 item仍不可入選。

### HF-MEM4-005 — Explainability、CLI、improve 與 L3 benchmark

**Priority：P1；L3 gate。依賴 004。**

擴充既有 CLI：

```text
hufu context outcomes <id>
hufu context explain-memory <id> --query <goal>
hufu context rebuild --aggregates
hufu context doctor --learning
```

`explain-memory` 至少輸出 base relevance、scope/applicability、utility lower bound、freshness、trust、harm penalty、final score、support/failure counts、policy version 與 retrieval ID；預設不顯示原文。

`explain-memory` 需要 `--project`、`--team`，並選擇互斥的 `--query` 或 `--retrieval-id`。`--query` 以目前資料、指定 scope／query／policy 重算 legacy shared persistent 排序：與 coordinator 共用同一個無副作用的排序核心（同一組候選上限、分數正規化、goal-line fallback、eligible set 與 mode），因此 `base_relevance` 是 runtime 正規化後的值，`ranking.selected` 與 runtime 選取一致。輸出另含 `schema_version: 2`、`recomputed: true`、`mode`／`mode_source`、各檢索途徑（exact／lexical／vector）的名次與分數、RRF 貢獻、`carried_score`、MMR 前後名次與 penalty、file-path boost、固定 enum 的 `reasons`（例如 `selected`、`inject_limit`、`candidate_limit`、`duplicate_content`、`outside_observed_candidates`），以及無法在 CLI 評估的 `not_evaluated`（`activation`、`token_budget`）。`outside_observed_candidates` 表示沒有任何檢索途徑在上限內回傳該項，不代表不相關。只有在 durable manifest 相符時才回報 `retrieval_id`；其餘都是重算結果，不是歷史執行紀錄。越權與不存在的 item 回同一個錯誤；輸出不含 query 原文與記憶內容，也不寫入任何紀錄。

設定了 semantic retrieval 時，`--query` 也重算語意 lane 與 auto 路由（設定為 hufu.yaml 加上該 team 的 `semantic-retrieval` 區塊；`--semantic-mode` 可覆寫），輸出多一個 `semantic` 區塊（mode、fusion、encoder 狀態、模型、generation、query 的路由與比例、fallback），頂層 `fusion` 為實際使用的 fusion。重算只讀現有的 active generation、不 refresh 也不寫 trace，見 [Semantic memory retrieval](../reference/semantic-retrieval.md#explaining-and-replaying)。

`--retrieval-id` 讀取該 item 的持久化 active-query manifest，不重查候選、不重排、不需要 query 明文。輸出 `schema_version: 3`、`recomputed: false`、`context_query` 的 policy／各 source effective mode／fallback、composite query hash 與 `query_status: query_plan_required`。顯示的是該次選入時的 score；manifest 未保存的 aggregate counters 在 JSON 顯示 null／`counter_status: unavailable`，文字顯示 unavailable。不把目前的 aggregate 或單一 `--query` 重算結果冒充歷史 selection。讀取前仍檢查 canonical item scope，並驗證 query attribution 與 composite hash；舊 manifest 缺少版本化 plan 時，須使用 `--query` 做明確標記的 legacy 重算。

### 有界 query hints（獨立 opt-in）

```yaml
context-routing:
  query-mode: active
```

`query-mode` 只接受 `legacy`、`active`，未設定為 legacy，與 `memory-learning.mode` 和 worker memory 的啟用相互獨立。這個設定不啟用 memory、不授予 scope 或工具權限，也不自動修改既有 team。Active policy 的版本、hints／source-row／deadline 上限與 fusion 權重／hash 隨 execution policy freeze；resume 更換模式或 policy 時拒絕，需要新的 run／workspace。舊 snapshot 缺少 query policy 時解讀為 legacy，default 的 configuration hash 與 schema 2 manifest 保留原契約。

Active 保留原 primary query，只從 admitted constraints、literal Verify、accepted dependency summaries 和 receipt-bound workset paths 取得 hints。Supplemental exact／lexical 不使用 vector，最多三個 scopes、每 scope 64 個實際 API source rows、8 次 exact 與1次 lexical，共用100ms child deadline。候選先通過原 scope／lifecycle／activation／allowed-ID gate，再套既有 K、reinforcement 與 compiler budget。搜尋錯誤、timeout 或 revision drift 丟棄整批 supplemental，以原 legacy bundles 編譯；外層取消停止 invocation。Restricted ancestry 的整個 private bundle 保持 legacy。

Active run 的 schema 3 manifest 記錄各 source 真正採用的 mode／fallback；memory query hash 是同一 attribution 的 composite hash。Active attempt 與 extra-model leaf 的 memory manifest 綁定 model execution identity，parent 保存各 leaf 的 manifest／receipt。曝光不等於 applied；各 leaf 的 outcome 仍共用 parent occurrence 的 signal credit cap，duplicate/replay 不增加 credit。算法、離線品質與成本限制見 [實作計畫](../implementation-plans/context-delivery.md) 及 [離線評估](../reference/context-query-offline-progress.md)。

已知限制：預設的 `legacy` fusion 讓 `rrf` 以第一個清單（lexical）的原始分數為起點再加上 reciprocal rank，所以 lexical 命中時 fused score 由原始 BM25 主導（`FusedScore == CarriedScore + LexicalRRF + VectorRRF`）；runtime 的 ×61 正規化只處理小於 1 的分數，因此 base relevance 的尺度會依語料大小而不同。`explain-memory` 會如實揭露這一點，並輸出使用的 `fusion`。

Memory policy snapshot 可以用 `retrieval.fusion` 選擇 shared persistent 排序的 fusion：

- 省略或 `legacy`：現行行為，既有 snapshot 的 revision hash 不變。
- `rrf_normalized`：只加總 reciprocal rank，並依非空清單數正規化到 (0,1]。
- `score_normalized`：把帶入的原始分數除以該清單的最大值，再以 `retrieval.fusion_carried_weight`（(0,1]，預設 0.8）與正規化的 reciprocal-rank 和混合。分數落在 (0,1]，且命中較強的項目在 MMR 之前不會排在較弱的後面。

非 legacy 的 fusion 在 runtime 只把分數截在 [0,1]、不再 ×61。未知值或超出範圍的權重會使整個 policy 無效。worker memory recall、`memory_query` 與 `hufu context query` 不受此參數影響。

切換前用唯讀的 replay 比較：

```text
hufu context ranking-replay --workspace <w> --project <p> --team <t> \
  (--query <q> ... | --queries-file <f> | --from-session) \
  [--candidate-fusion rrf_normalized|score_normalized] [--candidate-carried-weight <w>] \
  [--policy-version <v>] [--json]
```

設定了 semantic retrieval 時，baseline 與 candidate 都重放語意 lane 與 auto 路由；`--semantic-mode` 覆寫 baseline 的模式，`--candidate-semantic-mode` 設定 candidate 的模式（只給它而不給 `--candidate-fusion` 時，candidate 沿用 baseline 的 fusion，用來單獨比較語意 lane 的效果）。每個 query 在一次 replay 中只嵌入一次。

它以 `mode=ro`／`query_only` 開啟 store、不寫 trace，對每個查詢分別以 relevance ranker（off／observe／shadow）與 reinforced ranker（active），比較現行與候選 fusion 的選取結果：新增、移除、順序、Jaccard、最大 base relevance。有 experience aggregate 時，另比較 verified support、causal failure、negative weight 的筆數與平均 utility。`--from-session` 以 session 內 task 的 goal 近似重建 dispatch 查詢（manifest 只存 query hash）。輸出只含 ID、query hash、數值與 enum。

合成 L3 fixture 的 irrelevant-high-utility 情境（弱命中、高 utility 的記憶不應入選）結果如下：

| fusion | 大語料（300 筆 filler） | 小語料（無 filler） |
| --- | --- | --- |
| `legacy` | relevance、reinforced 都排除 | **relevance、reinforced 都選入** |
| `rrf_normalized` | 都選入 | 都選入 |
| `score_normalized`，權重 0.5 | relevance 排除、reinforced 選入 | relevance 排除、reinforced 選入 |
| `score_normalized`，權重 ≥0.75（預設 0.8） | 都排除 | 都排除 |

- 小語料的 BM25 接近 0，`legacy` 會退化成只看名次的尺度，所以同一個 gate 會隨語料大小而通過或失敗，這正是 BUG-01 的實際影響。
- 在 lexical-only 檢索（所有 runtime 注入路徑）下，reciprocal-rank 項不帶來 BM25 順序以外的資訊，只會壓縮差距；權重 0.70 在大語料仍失敗，所以預設 0.8。
- 選入不相關記憶時，結果指標（verified support、平均 utility）反而顯得變好。判讀 replay 時要同時看選取差異與結果指標。
- 這些是單一合成 fixture 的結果；切換預設之前，仍要在真實 workspace 上以 replay 確認。預設維持 `legacy`。

擴充 `internal/improve.Metrics`：

```text
memory_retrieval_count
memory_exposure_count
memory_applied_count
memory_attribution_coverage
memory_verified_assist_rate
memory_harmful_use_rate
memory_stale_retrieval_rate
memory_token_overhead
memory_assisted_retry_rate
memory_unassisted_retry_rate
```

`memory_token_overhead` 的分母是 prompt tokens：未命中 cache 的 input 加上 provider 回報的
cache read 與 cache write（`team.ExecutionUsage.PromptTokens`）。fantasy 的 openai-compatible
usage 對應會從 input 扣掉 cached tokens，所以只用 input 當分母會在 cache 命中時高估 overhead。
同一份報告另有 `prompt_cache_read_tokens`、`prompt_cache_creation_tokens`、
`prompt_cache_hit_rate`；它們與 `total_tokens` 使用相同的事件集合，與 overhead 分母的事件集合
不同，不要合併。

L3 benchmark 固定三組：positive transfer、irrelevant high-utility memory、stale/harmful memory。通過條件：

- retrieved-only item 的 positive/negative weight 均為 0。
- replay/rebuild deterministic。
- verified applied memory 排名可觀察地上升。
- causal verification failure 排名下降；unknown failure 不下降。
- rejected/superseded/expired item 永不注入。
- active completion/error 不劣於 base；harmful memory rate 必須為 0。
- memory token overhead 相對 baseline 不超過 10%。
- CLI、JSON output、Markdown report、TUI status、execution telemetry 對同一 policy/version/count 一致。

全部成立才可宣稱 L3。

### HF-MEM4-006 — Consolidation proposal

**Priority：P1；L4 第一階段。依賴 L3。**

擴充現有 `hufu context consolidate`，預設 dry-run：

```text
hufu context consolidate --project <id> [--apply-proposal]
hufu context consolidation show <proposal-id>
hufu context consolidation approve <proposal-id>
hufu context consolidation reject <proposal-id>
```

pipeline：deterministic pre-cluster（scope、kind、tool/action signature、file evidence、semantic similarity）→ LLM proposal（只產候選文字）→ source coverage／contradiction／authority／secret／scope widening／benchmark validation → candidate `ContextItem`。

LLM proposal 步驟由 `hufu context consolidate --apply-proposal --source <ids> --draft --team <name> [--model <m>] [--team-search-path <csv>]` 提供，與人工的 `--proposal-text` 互斥：

- 模型呼叫前先完成全部來源檢查（current confirmed、scope、experience support、記憶衝突 gate），來源內容合計超過 16000 runes 時拒絕並要求改用 `--proposal-text`。
- 同一組來源已有 `proposed` proposal 時直接回傳該 proposal，不呼叫模型。
- 模型只能回傳 strict JSON（`text`、`covered_source_ids`）；text 最多 2000 runes、不得含 secret、不得只是某一筆來源的原文，且 `covered_source_ids` 必須等於來源集合。任何失敗都不落庫。
- 模型呼叫前記下每筆來源的 content hash 與 aggregate revision；建立 proposal 的 transaction 比對這些版本，生成期間來源內容或 outcome 證據有變動就以 `source_revision_changed`／`aggregate_revision_changed` 拒絕，不落庫。人工文字不帶這些版本，維持只檢查門檻。
- 通過後走與人工文字相同的持久化路徑；candidate metadata 與 `memory_consolidation_proposed` payload 以 `proposal_origin`（`operator`／`model`）區分，模型路徑另記 `draft_model`。approve 仍需人工執行。

規則：

- proposal 必須列出所有 source ContextItem IDs 與 aggregate revision。
- 原始 item/event 永不刪除；以 `derived_from/supports/contradicts/supersedes/applies_to/failed_with` edge 連結。
- 記憶衝突（兩筆 confirmed 持久記憶互相矛盾）不使用 `contradicts` edge，而是記錄在 `context_pair_judgments`：edge 的主鍵 `(from_id, relation, to_id)` 無法記錄判定時的內容 hash、judge policy version、模型與人工審查狀態，而衝突判定是模型產生、可被人工 dismiss 的審查紀錄，不是知識圖譜關係。
- 單一 task 不得自動升 project；跨 project/team/global scope 必須人工批准。
- LLM 不能直接建立 confirmed item，也不能直接 supersede source。
- 建立、核准、拒絕各自是單一 SQLite 交易。建立時在交易內重新檢查來源（current confirmed、有效期、scope／kind、contradiction、open conflict、experience support），候選內容與同 scope／kind 既有項目相同時拒絕，同一組來源已有其他 `proposed` proposal 時拒絕；proposal ID 由排序後的來源 ID 與正規化後文字決定，重跑相同輸入回傳既有 proposal，並補寫 idempotent 的 `memory_consolidation_proposed` 事件。
- 核准以 create、approve、`consolidation show`、doctor 與 improve handoff 共用的同一份新鮮度判斷（固定 reason code）要求 `fresh`，並要求凍結的 content hash 與 aggregate revision 未變，且每個來源的最後一次強證據仍在 stale-after 內（`strong_evidence_stale`）。強證據會隨時間過期而沒有任何寫入，所以建立時新鮮的 proposal 到核准時仍可能被拒。已核准的 proposal 不能 reject；要替換已核准的合併知識，使用 `hufu context supersede`。
- `consolidation_proposal` 是保留的 source type：`hufu context confirm|reject` 與通用 repository 方法都拒絕它，只能透過 `consolidation approve|reject` 審核。唯一例外是 `hufu context supersede` 以同 scope 的 confirmed item 替換已核准的合併知識。
- 來源被 supersede 時，同一交易把使用它的 `proposed`／`approved` proposal 標為 `stale`，並把已核准的候選降回 `candidate`（因此離開 prompt）；以該候選為來源的 consolidation 也依序降級。`stale` proposal 不能 approve，可以 reject。
- operator 用 `hufu context retire <id...> --reason <text>` 撤銷沒有替代品、但已確認錯誤或過時的記憶：同一交易設定 `expires_at`（所有讀取路徑既有的過期判斷），以 reason `source_expired` 連動降級衍生的 consolidation，並保留紀錄與 redact 過的理由。candidate、已 supersede、已過期與 consolidation 產生的候選都會被拒絕；有 confirmed 替代品時改用 `supersede`。
- 沒有寫入事件的失效（過期、有效期結束、open conflict）由唯讀的 `hufu context doctor --consolidation --project <id> [--team <id>] [--json]` 回報：輸出每個 proposal 的狀態（`fresh`／`stale`／`blocked`／`invalid`）、reason code 與孤兒候選，不輸出內容、不修改任何資料。

### HF-MEM4-007 — Versioned memory policy experiment

**Priority：P1。依賴 006 與既有 `hufu improve`。**

工作：

1. policy snapshot 包含 retrieval、reinforcement、attribution、consolidation 參數及 revision hash。
2. 擴充既有 baseline/candidate compare，不另建 A/B framework。
3. 每次 candidate 只能改一類變數；若 model、team prompt 或 skills 同時改變，experiment 無效。
4. 新 gates：harmful rate=0、attribution coverage 達門檻、completion/error/retry 不退步、token overhead 不超限、stale rate 不上升。
5. passing candidate 只成為 `eligible_for_review`；採用需 explicit approval，並保留前一版以供 rollback。

### HF-MEM4-008 — Safe optimizer 與 Skill proposal

**Priority：P2；L4 gate。依賴 007。**

optimizer 只產 candidate，可調整 top-k、utility/freshness weight、threshold、memory prompt 排版與適用 agent category。

controlled exploration 只允許 read-only、sandbox、無 SSH/sudo/deployment/irreversible side effect 的 task；任何 `SideEffectClass != none` 或 recovery 不可自動化時 exploration 固定為 0。

穩定 procedural experience 可產生 `.agents/skills/<name>/SKILL.md` proposal，但必須走 candidate snapshot → benchmark → gates → PR/review → adoption → monitoring/rollback。不得呼叫自動發布或自動合併流程。

全部成立才可宣稱安全、可稽核的 L4。

## 8. 執行路徑覆蓋矩陣

| 路徑 | Retrieval manifest | Usage attribution | Outcome | Ranking |
| --- | --- | --- | --- | --- |
| normal DAG worker | 必須 | `TaskResult` | task/verify/acceptance | shadow/active |
| direct-agent | 必須 | `TaskResult`，無 submit 時 unavailable | task/verify/run gate | shadow/active |
| retry/resume | 還原或 deterministic 重建 | 綁定原 attempt | 不重複計分 | 同 policy revision |
| fast-path upgrade | 以 run/task/attempt/retrieval key 防重 | 不跨 path 借用 claim | 不重複 outcome | 一致 |
| extra-model worker | 各 model execution 分別曝光 | 與 normal 相同的 runtime-bound claim | parent occurrence 共用 signal cap | 同 normal |
| judge | exposure only（V1） | 不支援 | 不計 credit | base only |
| skeptic | 不採用 memory | 不支援 | 作客觀 outcome signal | 不適用 |
| coordinator | exposure only（V1） | 不支援 | 不計 credit | shadow only |
| unattended | 同 normal | 禁止 scope spoofing | acceptance/rollback 可作 signal | active 仍受 policy gate |
| dry-run | 只產 deterministic ranking/trace | 無 | 無 | 不寫 events/aggregate |

## 9. 失敗與 recovery 語意

| 失敗 | runtime 結果 | learning 結果 | 修復方式 |
| --- | --- | --- | --- |
| manifest 無法持久化 | model call 前 fail preflight，避免無法驗證 attribution | 不產 exposure | 修 store 後重試 task，尚未有 side effect |
| usage event append 失敗 | 不撤銷已完成 worker | claim 留在 receipt/session，但不計分 | repair/replay event，不重跑 worker |
| outcome event append 失敗 | task/acceptance outcome 保持 authoritative | 不更新 aggregate並標 learning gap | 由既有 task/receipt/manifest deterministic 補事件 |
| outcome credit 查詢失敗 | task/acceptance outcome 保持 authoritative | 停止本次 outcome 寫入並標記人工對帳，避免超過 signal 上限 | 檢查 session checkpoint 的 learning gap 與 durable events；不得重跑 worker 或盲目補寫 |
| aggregate update 失敗 | 不影響 task | 舊 ranking projection繼續使用並標 degraded | rebuild aggregates |
| shadow ranker 失敗 | 使用 base ranking | 記 telemetry | 修 policy/reducer |
| active ranker 失敗 | fail closed 回 base ranking並顯式標 degraded；不得靜默宣稱 active | 不寫虛假 policy success | doctor/rebuild |
| consolidation/optimizer 失敗 | production policy/context 不變 | proposal failed | 修 candidate，禁止自動 retry side effect |

`MemoryLearningReport` 的 JSON `event_counts_unavailable: true` 表示 EventStore
不存在或查詢失敗；此時既有 count 欄位的零值不是量測結果，Markdown 報告
改顯示 unavailable 而不列出虛假的零計數。查詢成功時不輸出該新增欄位，
維持既有成功報告的 JSON 形狀。`manual_review_gaps` 與
`pending_repair_gaps` 分別計數需人工對帳、可自動修復的 learning gap；
舊版缺少 repair event 與 idempotency key 的 credit gap 會在讀取和恢復時
歸類為需人工對帳，不會永遠佔用自動修復待辦。

## 10. 最低測試矩陣

```text
TestEventStoreSyncFailureIsObservable
TestEmitEventOnceSurvivesRestart
TestOnlyCompilerIncludedItemsBecomeExposures
TestMemoryManifestSurvivesSessionReplay
TestRetrievedMemoryDoesNotReceiveReward
TestUnknownMemoryIDFailsClosed
TestMemoryUseCannotCrossTaskOrAttempt
TestFreeTextResultCannotClaimAppliedMemory
TestExplicitAppliedMemoryReceivesVerifiedCredit
TestUnknownFailureDoesNotPenalizeMemory
TestCausalVerificationFailureDemotesMemory
TestOutcomeCreditIsCappedAndNormalized
TestOutcomeReducerIsIdempotent
TestAggregateCanRebuildFromRunEvents
TestResumeDoesNotDoubleCountOutcome
TestFastPathUpgradeDoesNotDoubleCountOutcome
TestUtilityCannotOverrideLowRelevance
TestCandidateExpiredSupersededRejectedAreNeverInjected
TestUntrustedMemoryCannotOverrideNormativeContext
TestShadowModeDoesNotChangePrompt
TestActiveRankingIsDeterministic
TestConsolidationPreservesSourceEvidence
TestContradictoryExperiencesAreNotMerged
TestCrossProjectWideningRequiresReview
TestMemoryPolicyCandidateCannotAutoAdopt
TestSideEffectTaskDisablesExploration
TestProductionRegressionKeepsPreviousPolicyAvailable
TestMemoryEventsAndReportsRedactContentAndSecrets
```

每個 runtime PR 必須各自執行：

```bash
go test ./...
go vet ./...
golangci-lint run
```

不得以 live Ollama、外部 API、Pilot checkout、真實 GitHub PR 或真實 infra mutation作為 unit/integration test 必要條件。

## 11. 建議交付順序

```text
PR 1  HF-MEM4-000  durability + baseline contracts
PR 2  HF-MEM4-001  retrieval manifest + exposure events
PR 3  HF-MEM4-002  TaskResult.MemoryUses + validation/replay
PR 4  HF-MEM4-003  outcome reducer + aggregate rebuild
PR 5  HF-MEM4-004  shadow/active reranker
PR 6  HF-MEM4-005  CLI + improve + L3 benchmark
PR 7  HF-MEM4-006  consolidation proposals
PR 8  HF-MEM4-007  policy experiments/promotion/rollback
PR 9  HF-MEM4-008  safe optimizer + Skill proposals
```

PR 1–4 不改 model-visible memory selection；PR 5 先 shadow，只有通過 PR 6 的 L3 gate 才允許 active。L4 的所有自動化都止於 proposal/candidate，production adoption 保持人工或明確 policy gate。

## 12. 明確非目標

- 不保存或 replay 完整 worker conversation。
- 不讓 memory 取代 dependency result、artifact store、receipt、verification、acceptance 或 rollback truth。
- 不建立 remote memory service、多使用者 ACL、加密系統或新的 graph database。
- 不讓 model 指定任意 run/task/attempt/agent/branch identity。
- 不把 Hufu core 寫成 Pilot 或其他 consumer-specific workflow。
- 不在 V1 用 contextual bandit/Thompson sampling；先證明 deterministic attribution/replay 正確。
- 不從歷史成功狀態反推未曾記錄的 memory usage。
- 不因 aggregate 或 benchmark passing 自動修改 team、Skill、policy 或 Git repository。

## 13. 最終驗收

L3：同一組 event 可重建相同 aggregate 與 ranking；只有 manifest 中實際 applied 且有客觀 outcome 的 memory 得到 credit；unknown failure 不誤傷；每個 score 可解釋；active benchmark 不退步且 harmful rate 為 0。

L4：多筆已驗證經驗可產生保留 provenance 的 consolidation/policy/Skill proposal；candidate 經固定 experiment gates；production 採用需要明確批准並可 rollback；任何有副作用任務都不做線上 exploration。
