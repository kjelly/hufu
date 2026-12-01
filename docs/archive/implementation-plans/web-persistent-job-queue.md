# Hufu Web 持久化任務佇列與配額冷卻續行實作規格

> Status: historical
> Authority: reference
> Verified-Commit: `76070f301956821917fdd396bc910e7f3e886a6f`
> Supersedes: —
> Superseded-By: —
> 日期：2026-12-01
> Repository：`kjelly/hufu`
> Reviewed baseline：`a5d4bbf76e938f268cc36d4bd07598cb14d4c3c0`（= `origin/main` @ 2026-12-01）
> Execution boundary：
> - WP0–WP3 的開發與自動化測試全部離線進行：使用 `t.TempDir()`、`t.Setenv("HUFU_STATE_HOME", ...)`、fake executor、可注入的假時鐘，不呼叫真實模型。
> - 只有 WP4 會呼叫真實模型：用 Ollama Cloud 實際跑 `hufu-code-review`，模型沿用 `~/.config/hufu/hufu.yaml` 與 team 設定，並以獨立的 `HUFU_STATE_HOME` 隔離狀態。
> - 已授權：建立 feature branch、commit、push、開 PR。
> - 未授權：合併 PR、寫入真實 `~/.local/state/hufu`、修改 `~/.config/hufu/hufu.yaml`。

## 0. 交付範圍與移除事項

本規格處理 `hufu serve` 的兩個缺口：

1. **只能單工執行**：現在用單一 JSON 檔（上限 50 筆）記錄任務，有任務在跑時，新提交會被 `errBusy` 擋下。
2. **配額冷卻後無法跨重啟續行**：provider quota cooldown 結束後，Web 無法在 `hufu serve` 重啟後自動續行。

任務結果與恢復的唯一權威，仍然是各 team managed workspace 的 `runtime.sqlite` 與 `hufu resume`。

| 優先級 | 工作包 | 交付價值 | 依賴 |
|---|---|---|---|
| P0 | WP0：執行／唯讀對帳邊界 | 在 `internal/webui` 定義 `Executor` 介面，在 `cmd/hufu` 實作子行程執行、`resume --dry-run` preflight 與 `InspectInvocation` | 無 |
| P0 | WP1：SQLite 持久化佇列、取消與啟動對帳 | 取代 50 筆 JSON 與 `errBusy`，支援 FIFO 排隊、去重、取消、重啟後對帳 | WP0 |
| P0 | WP2：Web 端配額冷卻等待與續行 | 子行程因配額冷卻而以 `partial` 結束後，job 進入 `waiting`，到期後經 preflight 再自動 `hufu resume`，可跨 `hufu serve` 重啟 | WP1 |
| P0 | WP3：Web 介面、schema 閘門與文件 | 前端支援排隊／取消／等待狀態；`jobs.sqlite` 新舊版本不相容時 fail closed；更新使用指南 | WP1–WP2 |
| P0 | WP4：真實 Ollama Cloud 驗收與 PR 交付 | 用 `hufu serve` 實際排隊跑兩個 code review 任務，再開 PR（不合併） | WP0–WP3 |

### 已移除的非目標（不是待辦，也不是 RFC）

1. **外部訊號與核准流程**：不實作通用 Signal Inbox、人工核准 envelope、`hufu jobs signal`、外部 Webhook／CI callback。
2. **步驟級續行**：不實作 `ExecutionContract.Steps` 細粒度續行或第三方冪等鍵承諾。
3. **跨主機後端**：不實作跨主機／PostgreSQL／Kubernetes World 後端或分散式 lease。
4. **平行 CLI 與 metrics**：不新增 `hufu jobs ...` 命令樹，也不新增 Prometheus metrics。
5. **runtime 提早讓出（原 WP2 §4.1）已移除**。原因：
   - 現有安全暫停（`coordinator_task_run.go:1554` 的條件加上 `parkWorksetCollectionForQuota`）只涵蓋 workset 任務，而且要求 `SideEffectNone`、沒有隔離 world、沒有執行過非唯讀工具；它只在 `--max-duration` 用完時才觸發。
   - 原規格要求「沒有任何 worker 持有未決副作用」，但目前沒有既有 API 能判斷這件事。
   - 因此不修改 runtime 行為、`runtime.sqlite` schema 或 `jsonRunOutput`。也不需要 runtime Migration 7 或 `mise run test-contracts`。
   - 唯一例外是 §2.3 的純讀取 decoder。
6. **不刻意製造真實配額耗盡**：真實配額路徑若在 WP4 剛好觸發就記錄下來；否則只由離線測試覆蓋。

## 1. 基準程式碼事實（已在 `a5d4bbf7` 核對）與共通安全不變量

### 1.1 基準程式碼現況

#### `cmd/hufu/servecmd.go`
- `serveWeb` 依序做這些事：
  1. 用 `workspace.DiscoverSubjectRoot(".")` 綁定單一專案。
  2. 用 `workspace.DefaultStateRoot()` 取得 state root。`HUFU_STATE_HOME` 可用絕對路徑覆寫，見 `internal/workspace/state_root.go`。
  3. 在 `<stateRoot>/web/serve.lock` 用 `fsutil.TryLockExclusive` 取得獨占鎖。
- `webCLI.run` 用 `processutil.RunContextCommand` 執行：
  ```
  hufu run --team=<team> --unattended --output=json --event-format=jsonl --max-duration=3600 -- <prompt>
  ```
  - 子行程環境會移除 `HUFU_WEB_PASSWORD`。
  - stdout 解析成 `jsonRunOutput`（`cmd/hufu/json_output.go`），已有 `invocation_id`、`run_id`、`outcome`、`result`、`stop_reason`、`reason` 欄位。
  - stderr JSONL 由 `webProgress` 解析成 `jsonStatusEvent`，含 `invocation_id`、`run_id`。

#### `internal/webui`
- `jobs.go`：
  - 以 `<stateRoot>/web/<hex sha256(project)>.json` 保存最多 `maxJobs = 50` 筆 `Job`。
  - 有任務在跑（`j.done != nil`）時，新提交回 `errBusy`，HTTP `409`。
  - `openJobs` 啟動時若本專案第一筆是 `running`：
    - 沒帶 `--acknowledge-interrupted`：仍會啟動，但設定 `saveErr`，拒絕新提交。
    - 有帶：把它改成 `interrupted` 並寫回檔案。
  - 正常關機時，執行中的任務會被標成 `interrupted`，下次啟動不需要確認。
  - `checkOtherProjects` 會在同目錄其他 `*.json` 的第一筆是 `running` 時拒絕啟動。
- `server.go`：
  - Basic Auth：`user == "hufu"`，密碼以 constant-time 比對 SHA-256。
  - 回應帶 CSP 與 no-store header。
  - `POST /api/jobs` 要求 `Content-Type: application/json`、`X-Hufu-Request: web`，且 `Sec-Fetch-Site != cross-site`。
- `static/app.js`：只要有任一 job 是 `running`，就停用 `#submit`。
- 既有測試：
  - `internal/webui/server_test.go`：`TestPersonalWebTaskLifecycle`、`TestPersonalWebHistoryAndRequestGuards`、`TestInterruptedJobRequiresAcknowledgement`、`TestInterruptedJobBlocksOtherProjects`
  - `cmd/hufu/servecmd_test.go`：`TestWebProgressReadsSplitJSONL`、`TestServeListenAddress`

#### 配額冷卻（`internal/team/provider_quota.go`、`internal/ollamaquota/cooldown.go`）
- `providerQuotaJournal.Save` 會寫入 `provider_quota_cooldown` 事件：
  - payload 是未匯出的 `providerQuotaState{"identity","until"}`。
  - `until` 為零值代表冷卻已解除。
  - 事件帶有執行中 run 的 `RunID` 與 `BranchID`。
- `ollamaquota` 在 acquire 時會從 journal 載入 `until` 並睡到期，所以 `hufu resume` 遇到未到期的冷卻會自己在行程內等待。
- 冷卻只發生在 Ollama quota 路徑。
- 牆鐘排空時，run 以 `outcome=partial`、`stop_reason=budget_exceeded`、exit code `7` 結束（`run_result.go:402`）。原因文字是 `provider quota wait or resend stopped at the invocation wall-clock limit. N admitted tasks remain pending for resume.`

#### `hufu resume`（`cmd/hufu/resumecmd.go`、`resume_preflight.go`）
- 旗標：
  - `--team`
  - `--branch`
  - `--run`：只檢查該 run 屬於所選 branch lineage，不會回退到那個 run。
  - `--dry-run`
  - `--unattended`、`--output`、`--event-format`、`--max-duration`
- `--dry-run` 的行為：
  - 以 ReadOnly 解析 workspace，不取 workspace lock。
  - 經 `runResumeSourcePreflight` → `coordinator.AssessResumeSource` 輸出 JSON。
- preflight 能擋的範圍就是現有能力：frozen launch policy／profile 漂移、branch／run lineage、managed workspace 版本綁定。
- versioning 在 off／observe 模式時，不會偵測專案檔案漂移。**本規格不承諾超出既有 preflight 的漂移偵測。**

#### 唯讀查詢 API
- `team.OpenEventStoreReadOnly(controlRoot)`：
  - 底層用 `runtimestore.OpenReadOnly` 建立私有 snapshot，不改動來源檔案。
  - 沒有 `runtime.sqlite` 時，回傳包裹 `os.ErrNotExist` 的錯誤。
- `(*EventStore).QueryEvents(team.EventQuery{RunID, Types, TaskID, Attempt, BranchID})`
  - `RunEvent` 帶有 `InvocationID`、`RunID`、`BranchID`。
  - `run_finished` 的 payload 是 `team.RunFinishedEventPayload{Outcome, Response, StopReason, Reason, ...}`。
- Workspace：
  - `workspace.NewManager(stateRoot)` → `Resolve(ctx, workspace.ResolveRequest{StartDir, TeamName, Mode: workspace.ResolveExisting})`
    - 回傳 `Resolution{Managed, WouldCreate, WorkspaceID, ControlRoot}`。
    - 找不到時回傳 `workspace.ErrNotFound`。
  - `workspace.AcquireWorkspaceLocks(stateRoot, []string{id})` 不會阻塞；被佔用時回傳包裹 `workspace.ErrBusy` 的錯誤。

#### `internal/sqlmigrate`
- 提供 `Apply(ctx, db, subject, migrations, now)` 與 `Verify(ctx, db, subject, migrations)`。
- 遇到未知或改名的版本、或 checksum 不符時，會回錯（fail closed）。
- SQLite driver 是 `modernc.org/sqlite`（driver name `"sqlite"`）。可寫入 DSN 的慣例見 `internal/runtimestore/store.go` 的 `writableDSN`：WAL 與 busy_timeout pragma。

### 1.2 共通安全不變量

1. **權威分離**：
   - 任務狀態與 canonical `RunOutcome` 的唯一權威是 team `runtime.sqlite`。RunOutcome 可能值：`completed`、`unverified`、`partial`、`blocked`、`failed`、`cancelled`、`stalled`。
   - `jobs.sqlite` 只記錄排程狀態與關聯。`outcome` 欄位只能寫入 runtime 或子行程 stdout 回報的值，不得自行編造（例如 preflight 失敗時，不得把 outcome 改成 `blocked`）。
2. **單一排程者與孤兒行程防護**：
   - 沿用 `<stateRoot>/web/serve.lock`，同一 state root 同時只能有一個 `hufu serve`。
   - 對帳以及每次啟動子行程前，都要先探測目標 team 的 workspace lock。被佔用時不得啟動子行程。
3. **同專案嚴格依序**：
   - 同一專案同時最多一個 job 處於 `running` 或 `cancelling`。
   - `waiting` 的 job 仍佔據佇列首位，後面的 `queued` 不執行，直到它結束或被取消。這是為了避免其他任務推進同一個 team branch，或改動 `subject_root`。
   - 各專案的 job 只在 `hufu serve` 綁定該專案時才會執行。
4. **不盲目重放**：
   - 續行一律經由 `hufu resume`，並先通過 `--dry-run` preflight。
   - 對狀態不明的 job，不得重新跑一次 `hufu run`。
   - `interrupted` 的 job 永不自動重跑。
5. **只在子行程結束後才等待**：`waiting` 只能在子行程已退出、且 team workspace lock 已釋放後才進入，不在行程內暫停 runtime。
6. **等待預算**：
   - 每個 job 受 `MaxQuotaWaitsPerJob`（預設 8）與 `MaxTotalQuotaWait`（預設 24h）限制。
   - 超出上限時，以既有 canonical `partial` 結算為 `finished`，不無限循環。
7. **Schema fail closed**：`jobs.sqlite` 經 `sqlmigrate.Apply` 保護，舊版 binary 開啟新版資料庫時必須拒絕。
8. **機密與權限**：
   - `<stateRoot>/web/` 權限 `0700`，`jobs.sqlite` 權限 `0600`。
   - 不保存 `HUFU_WEB_PASSWORD`、API key 或環境變數。
   - 寫入 `progress`／`result` 與 HTTP 錯誤的文字，一律先經過 `utils.RedactSecrets`。

### 1.3 程式碼規範

- 每個檔案保持在 800 行以下。
- 錯誤一律以 `fmt.Errorf("doing X: %w", err)` 包裹。
- 測試採 table-driven。
- 不得對具名 team 加入特例分支（遵守 AGENTS.md 的 Core / Agent-Team Boundary）。
- `internal/webui` 不得 import `cmd/hufu`。

## 2. WP0：執行／唯讀對帳邊界

### 2.1 `internal/webui` 介面（新檔 `executor.go`、`clock.go`）

```go
type Executor interface {
	RunInitial(ctx context.Context, job Job, onUpdate func(Update)) (RunResult, error)
	PreflightResume(ctx context.Context, target ResumeTarget) error // nil 表示通過；error 帶去機密的拒絕原因
	RunResume(ctx context.Context, target ResumeTarget, onUpdate func(Update)) (RunResult, error)
	// invocationID 為空字串時，只探測 lease：回傳 lease_busy 或 not_found。
	InspectInvocation(ctx context.Context, team, invocationID string) (InvocationStatus, error)
}

type ResumeTarget struct{ Team, BranchID, RunID string }

type InvocationState string // "lease_busy" | "not_found" | "unfinished" | "finished"

type InvocationStatus struct {
	State                       InvocationState
	RunID, BranchID             string
	Outcome, StopReason, Result string
	QuotaCooldownUntil          time.Time // 零值代表沒有未解除的冷卻
}

type RunResult struct{ InvocationID, Outcome, StopReason, Result string } // 保留現有欄位，新增 StopReason

type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}
```

- `Commands` 改成 `{Teams, Results, Executor}`，移除 `Runner` 型別。
- `webui.New` 改為 `New(ctx context.Context, opts Options) (*Server, error)`：

```go
type Options struct {
	StateDir    string // <stateRoot>/web
	ProjectRoot string // canonical subject root；project_hash = hex(sha256(ProjectRoot))，與舊 JSON 檔名一致
	Password    string
	Commands    Commands
	Acknowledge bool
	Clock       Clock  // nil 時使用真實 UTC 時鐘
	Limits      Limits // 零值欄位使用預設值
}

type Limits struct {
	MaxPendingJobs      int           // 預設 100
	MaxTerminalJobs     int           // 預設 200
	MaxQuotaWaitsPerJob int           // 預設 8
	MaxTotalQuotaWait   time.Duration // 預設 24h
	LeaseRetryInterval  time.Duration // 預設 30s
}
```

### 2.2 `cmd/hufu` 實作（新檔 `serve_executor.go`；`servecmd.go` 只負責組裝）

| 方法 | 指令 | 行為 |
|---|---|---|
| `RunInitial` | 與現行 `webCLI.run` 相同 | 回傳值多帶 `StopReason` |
| `PreflightResume` | `hufu resume --team=T --branch=B --run=R --dry-run --output=json` | timeout 2 分鐘。exit 0 且 stdout 是合法 JSON 才算通過；否則回傳帶去機密 stderr 末行的錯誤 |
| `RunResume` | `hufu resume --team=T --branch=B --run=R --unattended --output=json --event-format=jsonl --max-duration=3600` | stdout／stderr 的處理方式與 `RunInitial` 相同 |

三個方法共用 `webCLI.command`：工作目錄設為專案根目錄，環境變數移除 `HUFU_WEB_PASSWORD`。

### 2.3 `InspectInvocation`（新檔 `cmd/hufu/serve_inspect.go`）

1. **解析 workspace**：
   - 呼叫 `workspace.DefaultStateRoot()`，再 `workspace.NewManager(stateRoot).Resolve(ctx, ResolveRequest{StartDir: project, TeamName: team, Mode: ResolveExisting})`。
   - 遇到 `ErrNotFound`、`!Managed` 或 `WouldCreate`，回傳 `not_found`。
2. **探測 lease**：
   - 呼叫 `workspace.AcquireWorkspaceLocks(stateRoot, []string{res.WorkspaceID})`。
   - `errors.Is(err, workspace.ErrBusy)` → 回傳 `lease_busy`。
   - 取得鎖後立刻 `Close()`。
   - `invocationID == ""` 時到此結束，回傳 `not_found`。
3. **開啟事件庫**：`team.OpenEventStoreReadOnly(res.ControlRoot)`。若錯誤是 `os.ErrNotExist`，回傳 `not_found`。
4. **查詢 run 事件**：
   - 用 `QueryEvents(EventQuery{Types: []string{run_started, run_finished}})` 查詢，再在記憶體中依 `InvocationID` 過濾。
   - 有 `run_finished`：取最後一筆，回傳 `finished`。
     - 解碼 `RunFinishedEventPayload`，取得 `Outcome`、`StopReason`、`Response`。
     - `Response` 去機密後存入 `Result`；超過 64 KiB 時，沿用現行替代文字。
     - `RunID`、`BranchID` 取自事件 envelope。
   - 只有 `run_started`：回傳 `unfinished`。
   - 都沒有：回傳 `not_found`。
5. **計算冷卻**（只在 `finished` 時）：
   - 查詢 `provider_quota_cooldown` 中 `RunID` 等於該 run 的事件。
   - 每個 identity 取最後一筆；在 `until` 非零的那些當中取最大值，填入 `QuotaCooldownUntil`。
   - payload 解碼要用 `internal/team` 新增的純讀取 helper：`team.ProviderQuotaCooldownFromEvent(RunEvent) (identity string, until time.Time, err error)`。不要在 `cmd/hufu` 複製未匯出的結構。這是本規格唯一允許的 `internal/team` 變更，並需在 `provider_quota_test.go` 加測試：`providerQuotaJournal.Save` 寫出的事件能被這個 helper 正確讀回。
6. **錯誤處理**：其他 I/O 或 schema 錯誤，包括 `runtime.sqlite` migration 版本比 binary 新的情況，一律原樣包裹後回傳 error，不得猜測狀態。

### 2.4 WP0 驗收（`cmd/hufu/serve_inspect_test.go`、`serve_executor_test.go`）

`InspectInvocation` 測試：

- 用 `t.Setenv("HUFU_STATE_HOME", t.TempDir())` 隔離狀態。
- managed workspace fixture 參考 `cmd/hufu/workspace_resolver_test.go` 建立；事件用 `team.OpenEventStore(controlRoot)` 寫入。
- 以 table-driven 涵蓋五種結果：`lease_busy`（測試中持有 `AcquireWorkspaceLocks`）、`not_found`、`unfinished`、`finished`、`finished` 並帶未到期冷卻。另外驗證冷卻已解除（最後一筆 `until` 為零）時，`QuotaCooldownUntil` 為零。
- 唯讀證明：呼叫前後 `runtime.sqlite`，以及存在時的 `-wal`／`-shm`，檔案位元組與 mtime 都不變。

`PreflightResume`／`RunResume` 測試：

- 把 `webCLI.executable` 換成 test helper process，驗證：
  - argv 完全符合 §2.2；
  - 環境變數不含 `HUFU_WEB_PASSWORD`；
  - exit code 與 stdout 的解析正確。

## 3. WP1：SQLite 持久化佇列、取消與啟動對帳

### 3.1 儲存位置與舊 JSON 唯讀相容

- **檔案配置**：
  - `internal/webui/store.go`：`jobs.sqlite` 的開啟、migration 與 CRUD
  - `store_legacy.go`：讀取舊 JSON
  - `scheduler.go`：排程迴圈
  - `server.go`：HTTP
  - 拆完後刪除舊 `jobs.go`，或只留型別定義。
- **路徑與開啟方式**：
  - 檔案在 `<StateDir>/jobs.sqlite`。
  - 開啟前先以 `0600` 建立檔案，開啟後再 `Chmod(0600)`。
  - DSN 仿照 `runtimestore.writableDSN`：WAL、busy_timeout。
  - `db.SetMaxOpenConns(1)`。
- **migration**：`sqlmigrate.Apply(ctx, db, "web jobs", webJobMigrations, clock.Now)`。
- **舊 `<project_hash>.json` 的處理**：
  - 永不刪除，也不改寫。唯一例外沿用現行行為：帶 `--acknowledge-interrupted` 時，把第一筆 `running` 改成 `interrupted`。
  - `GET /api/jobs`：在 SQLite 的 job 之後附上舊 JSON 的項目，依 `id` 去重，SQLite 優先。
  - 舊 JSON 第一筆仍是 `running` 且未確認時，視同本專案有未確認的中斷（見 §3.4）。

### 3.2 Schema（`webJobMigrations` Version 1，名稱 `"web jobs"`）

資料表 `web_jobs`：

| 欄位 | 型別與約束 | 說明 |
|---|---|---|
| `seq` | `INTEGER PRIMARY KEY AUTOINCREMENT` | 嚴格保序 |
| `project_hash` | `TEXT NOT NULL` | `hex(sha256(project_root))` |
| `project_root` | `TEXT NOT NULL` | canonical subject root |
| `id` | `TEXT NOT NULL` | 客戶端 UUID；`UNIQUE(project_hash, id)` |
| `request_sha256` | `TEXT NOT NULL` | `hex(sha256(team + "\x00" + trimmed prompt))` |
| `team` | `TEXT NOT NULL` | |
| `prompt` | `TEXT NOT NULL` | 只存在權限 `0600` 的資料庫內，不寫入 log |
| `state` | `TEXT NOT NULL CHECK(state IN ('queued','running','waiting','cancelling','finished','failed','cancelled','interrupted'))` | |
| `acknowledged` | `INTEGER NOT NULL DEFAULT 0` | 只對 `interrupted` 有意義 |
| `created_at` / `updated_at` | `TEXT NOT NULL` | UTC RFC3339Nano |
| `started_at` | `TEXT NOT NULL DEFAULT ''` | 第一次進入 `running` 的時間 |
| `not_before_utc` | `TEXT NOT NULL DEFAULT ''` | `waiting` 的喚醒時間 |
| `wait_count` | `INTEGER NOT NULL DEFAULT 0` | |
| `total_wait_ms` | `INTEGER NOT NULL DEFAULT 0` | 累計的預計等待毫秒數 |
| `initial_invocation_id` | `TEXT NOT NULL DEFAULT ''` | 第一次執行的 invocation |
| `invocation_id` | `TEXT NOT NULL DEFAULT ''` | 最新一次的 invocation |
| `run_id` / `branch_id` | `TEXT NOT NULL DEFAULT ''` | 取自 `InspectInvocation` |
| `progress` | `TEXT NOT NULL DEFAULT ''` | 去機密後的進度或診斷文字 |
| `outcome` | `TEXT NOT NULL DEFAULT ''` | canonical `RunOutcome` |
| `result` | `TEXT NOT NULL DEFAULT ''` | 最終回應，上限 64 KiB |

索引：`(project_hash, seq)` 與 `(state, project_hash)`。

**`Job` JSON**：
- 保留現有欄位名稱。
- `started_at` 改為 `omitzero`。
- 新增 `created_at`、`not_before`（`omitzero`）、`wait_count`、`initial_invocation_id`、`run_id`、`branch_id`。
- `GET /api/jobs` 依 `seq` 由新到舊排序。

### 3.3 狀態轉移（唯一合法轉移；每次轉移在單一 SQLite 交易內完成）

| 目前狀態 | 事件 | 新狀態 |
|---|---|---|
| `queued` | 成為佇列首位，且 lease 探測為 `not_found` | `running`（寫入 `started_at`，啟動 `RunInitial`） |
| `queued` | 成為佇列首位，但 lease 為 `lease_busy` | 維持 `queued`；`progress` 設為 "waiting for team workspace lock"，`LeaseRetryInterval` 後重新探測 |
| `queued` / `waiting` | 取消 | `cancelled` |
| `running` | 子行程退出 | 依 §4.1 分類 |
| `running` | 取消 | `cancelling`，並呼叫該 job 的 `context.CancelFunc` |
| `cancelling` | 子行程退出 | 呼叫 `InspectInvocation`：<br>• `finished` 且 outcome ≠ `cancelled` → `finished`（寫入 canonical outcome／result）<br>• `lease_busy` 或發生錯誤 → `interrupted`（`acknowledged=0`）<br>• 其他 → `cancelled` |
| `waiting` | 到期 | 依 §4.2 處理 |
| `running` / `cancelling` | 伺服器關閉（ctx 取消），子行程已退出 | 若 `InspectInvocation` 為 `finished`，依 §4.1 分類；否則 → `interrupted`，lease 空閒時 `acknowledged=1`，被佔用時 `=0` |

`onUpdate` 帶來新的 `InvocationID` 時，必須立即寫入 `invocation_id`；若 `initial_invocation_id` 為空，一併寫入。`progress` 只在記憶體中更新，等狀態轉移時再一起寫入資料庫；`GET /api/jobs` 會疊加記憶體中的最新 progress。

### 3.4 排程迴圈

- 每個 `Server` 只有一個 goroutine 負責排程。以下事件會喚醒它：新提交、取消、子行程結束、timer 到期、ctx 結束。
- 佇列首位是本專案中 `seq` 最小、且狀態為 `queued`／`running`／`waiting`／`cancelling` 的 job。
- 下列情況暫停佇列：
  - 本專案有 `interrupted` 且 `acknowledged=0` 的 job；
  - 舊 JSON 有未確認的 `running`。
- `Server.Wait()` 會等排程 goroutine 與執行中的子行程都結束。

### 3.5 HTTP API

保留現有 Basic Auth、安全 header，以及 CSRF 檢查：`application/json`、`X-Hufu-Request: web`、`Sec-Fetch-Site != cross-site`。

#### `POST /api/jobs`

依序檢查：

1. 驗證輸入（沿用現有規則）。
2. 去重：`(project_hash, id)` 已存在，或 id 出現在舊 JSON 中：
   - `request_sha256` 相同 → `202` 並回傳既有 Job；
   - 不同 → `409`。
3. 佇列暫停中（§3.4）→ `409`。
4. 本專案 `queued`／`running`／`waiting`／`cancelling` 的總數 ≥ `MaxPendingJobs` → `409`。
5. 以上都通過：寫入 `queued`，喚醒排程迴圈，回 `202`。

#### `POST /api/jobs/{id}/cancel`

- 認證與 CSRF 檢查同上。
- 回應：
  - `queued`／`waiting` → `200`，狀態變成 `cancelled`。
  - `running` → `202`，狀態變成 `cancelling`。
  - 已處於終端狀態或 `cancelling` → `200`，狀態不變。
  - id 不存在 → `404`。

### 3.6 啟動對帳（`New()` 內，受 `serve.lock` 保護）

1. **`checkOtherProjects`**：以下任一成立就讓 `New()` 回錯：
   - 其他 `project_hash` 有 `running`、`cancelling`，或 `acknowledged=0` 的 `interrupted`；
   - 同目錄其他舊 `*.json` 的第一筆是 `running`。
2. **對帳本專案的 `running` 與 `cancelling`**：對每一筆呼叫 `InspectInvocation(team, invocation_id)`：
   - `lease_busy` → `New()` 回錯，請操作者先停止殘留的 `hufu` 行程再重啟。
   - `finished` → 依 §4.1 分類，可能變成 `finished` 或 `waiting`。這種情況**不需要** `--acknowledge-interrupted`。
   - 其他情況（包括 `invocation_id` 為空）→ `interrupted`、`acknowledged=0`。
   - 回傳 error → `interrupted`、`acknowledged=0`。
3. **`--acknowledge-interrupted`**：對本專案每一筆 `acknowledged=0` 的 `interrupted` 做 lease 探測：
   - 空閒 → 設為 `acknowledged=1`；
   - 被佔用 → `New()` 回錯。

   舊 JSON 沿用現有行為。確認過的 job 不會被重跑。
4. **`queued`、`waiting`**：維持原狀，交由排程迴圈處理。

### 3.7 保留上限

- 非終端 job，以及 `acknowledged=0` 的 `interrupted`，永遠不清除。
- 每個專案的終端 job 最多保留 `MaxTerminalJobs` 筆；超過時，在每次有 job 進入終端狀態後刪除最舊的幾筆。
- 清除只刪 `web_jobs` 的資料列，絕不碰 `runtime.sqlite`。

## 4. WP2：Web 端配額冷卻等待與續行

### 4.1 子行程退出後的分類

`RunInitial` 或 `RunResume` 回傳後，若狀態不是 `cancelling`：

1. 取得 invocation ID：優先用 `RunResult.InvocationID`，否則用最後一次 `Update` 帶來的值。拿到後呼叫 `InspectInvocation`。
2. 依結果處理：
   - **`lease_busy`**：→ `interrupted`、`acknowledged=0`。
   - **`finished`**：
     - 以 runtime 的 outcome／result 為準，寫入 `run_id`、`branch_id`。
     - 若符合冷卻候選條件，進入 §4.2 的等待判定；否則 → `finished`。
     - 冷卻候選條件（三者同時成立）：
       - `Outcome == "partial"`
       - `StopReason == "budget_exceeded"`
       - `QuotaCooldownUntil.After(clock.Now())`
   - **`unfinished`、`not_found` 或回傳 error**：
     - `RunResult.Outcome` 不為空 → `finished`，沿用 stdout 結果（現行行為）；
     - 伺服器正在關閉 → 依 §3.3 最後一列處理；
     - 其他 → `failed`，`progress` 記錄去機密的錯誤。
   - **任何情況下都不得在這裡進入 `waiting`。**

### 4.2 進入 `waiting`

1. **檢查等待預算**：以下兩項都必須成立：
   - `wait_count < MaxQuotaWaitsPerJob`
   - `total_wait_ms + (until - now) ≤ MaxTotalQuotaWait`

   任一不成立 → `finished`（`outcome=partial`），`progress` 記錄「quota wait budget exhausted」以及可手動執行的 `hufu resume --team=... --branch=... --run=...` 指令。
2. **執行 preflight**：呼叫 `PreflightResume({team, branch_id, run_id})`。被拒絕 → `failed`，`outcome` 維持 `partial`，`progress` 記錄拒絕原因。
3. **寫入 `waiting`**：
   - `not_before_utc = until.UTC()`
   - `wait_count + 1`
   - `total_wait_ms += (until - now)` 的毫秒數

   此時子行程已退出，workspace lock 已釋放。
4. **佇列位置**：這個 job 仍是佇列首位，排程迴圈設定 timer 到 `not_before_utc`。

### 4.3 喚醒

1. timer 觸發，或重啟時發現已到期時，先重新檢查 `clock.Now() >= not_before_utc`：
   - 尚未到期（例如時鐘倒退）→ 重新設定 timer。
   - 只有 `waiting` → `running` 這一次交易成功的呼叫者，才能啟動 `RunResume`；重複觸發的 timer 因此不會重複執行。
2. 再呼叫一次 `PreflightResume`。被拒絕 → `failed`（同 §4.2 第 2 步），不呼叫 `RunResume`。
3. 若 lease 為 `lease_busy` → 維持 `waiting`，`LeaseRetryInterval` 後重試。
4. 一切通過：狀態改為 `running`，呼叫 `RunResume`。
   - 新的 invocation 寫入 `invocation_id`，`initial_invocation_id` 保留不變。
   - 子行程結束後回到 §4.1 分類，可能再次進入 `waiting`，受預算限制。

### 4.4 WP2 驗收（`internal/webui`，使用 fake `Executor` 與 fake `Clock`）

- **讓出後等待**：fake `RunInitial` 回傳 `partial`／`budget_exceeded`，`InspectInvocation` 給出 `until = now+2h`。預期：
  - job 進入 `waiting`；
  - `waiting` 期間 `RunInitial`／`RunResume` 都沒有被呼叫；
  - 排在後面的 `queued` job 不啟動。
- **跨重啟**：
  1. 關閉 `Server`，以 `now+1h` 的時鐘重開：維持 `waiting`，呼叫數為 0。
  2. 時鐘推進到 `now+2h`：`PreflightResume` 呼叫 1 次，然後 `RunResume` 呼叫 1 次。
  3. 完成後結算為 `finished`，接著下一個 `queued` job 啟動。
- **preflight 拒絕**：`PreflightResume` 回錯 → `failed`，`outcome=partial`，`RunResume` 呼叫數為 0。
- **時鐘異常**：時鐘倒退，或 timer 重複觸發 → `RunResume` 不會在 `not_before` 之前執行，也不會執行超過一次。
- **超出等待預算**：超過 `MaxQuotaWaitsPerJob` 或 `MaxTotalQuotaWait` → `finished`／`partial`，不再等待。
- **非冷卻的 partial**：`partial` 但 `StopReason` 不是 `budget_exceeded`，或 `QuotaCooldownUntil` 已過期 → 直接 `finished`，不進入 `waiting`。
- **InspectInvocation 錯誤**：回傳 error 時絕不進入 `waiting`。

## 5. WP3：Web 介面、schema 閘門與文件

- **Schema 閘門**：在 `jobs.sqlite` 的 `schema_migrations` 預先插入未知的版本 2，或竄改版本 1 的 checksum，`New()` 必須回錯；`hufu serve` 因此拒絕啟動。
- **前端**（`internal/webui/static/app.js`、`index.html`、`style.css`）：
  - `#submit` 只在以下情況停用：`submitting`、`!team.value`、佇列因未確認的中斷而暫停（由 `GET /api/jobs` 是否含 `interrupted` 且未確認來判斷）。
  - 為了讓前端判斷，`Job` JSON 要加上 `acknowledged`。
  - 以文字標籤顯示八種狀態，不能只靠顏色區分。`waiting` 顯示為 `waiting (until <本地時間>)`。沿用 `color-scheme: light dark`。
  - `queued`、`waiting`、`running` 的 job 要有 `Cancel` 按鈕，送出 `POST /api/jobs/{id}/cancel`，帶 `Content-Type: application/json` 與 `X-Hufu-Request: web`。
  - 遵守現有 CSP：不使用 inline script 或 style。
- **文件**：更新 `docs/guides/personal-web.md`，內容包括：
  - 多任務排隊與 FIFO；
  - 取消；
  - 配額冷卻 `waiting` 與自動續行，以及預算上限；
  - 各專案的 job 只在 `hufu serve` 綁定該專案時才會執行；
  - `jobs.sqlite` 的位置、終端 job 200 筆的保留上限；
  - 舊 JSON 唯讀相容；
  - `--acknowledge-interrupted` 的新語意。

  不需要修改 `docs/architecture/execution-runtime.md`，因為 runtime 行為沒有變。

## 6. 離線驗證

### 6.1 故障注入矩陣（全部是自動化測試）

| ID | 場景 | 必須成立的結果 | 測試位置 |
|---|---|---|---|
| F01 | 同一 `(id, team, prompt)` 並發提交 100 次；同 id 但 payload 不同 | 只有 1 筆 job、執行 1 次；payload 不同的回 `409` | `internal/webui` |
| F02 | 執行中連續提交多筆；超過 `MaxPendingJobs` | 依 FIFO 執行，同時執行數最多 1；超出上限回 `409` | `internal/webui` |
| F03 | 有 `queued` job 時重啟 `Server` | job 不遺失，依序執行 | `internal/webui` |
| F04 | 重啟時 `InspectInvocation` 回傳 `finished` | 自動結算為 `finished`，不需要 ack，也不重跑 | `internal/webui` |
| F05 | `running` 時崩潰（`invocation_id` 為空或為 `unfinished`） | 重啟後變成 `interrupted`，佇列暫停；帶 ack 重啟後才恢復，且不重跑 | `internal/webui` |
| F06 | lease 被佔用（啟動對帳時、`queued` 要啟動時、`waiting` 要喚醒時） | 啟動對帳時 `New()` 回錯；另外兩種情況都不啟動子行程，等待後重試 | `internal/webui` |
| F07 | 同一 state root 的另一專案有未確認的中斷（分別測 `jobs.sqlite` 與舊 JSON） | `New()` 回錯 | `internal/webui` |
| F08 | 取消 `queued`、`waiting`、`running`；取消與完成同時發生 | `queued`／`waiting` 立即取消，執行數 0；`running` 等子行程退出後依 §3.3 結算，之後才啟動下一筆 | `internal/webui`（`-race`） |
| F09 | 冷卻讓出 → 關閉 → 未到期時重開 → 到期 | 見 §4.4 | `internal/webui` |
| F10 | `PreflightResume` 拒絕 | `failed`，`RunResume` 呼叫數 0 | `internal/webui` |
| F11 | 等待預算用盡 | `finished`／`partial` | `internal/webui` |
| F12 | `jobs.sqlite` 有未知版本或 checksum 不符；`InspectInvocation` 遇到 `runtime.sqlite` 版本比 binary 新 | `New()` 回錯；Inspect 回傳 error，且不進入 `waiting` | `internal/webui`、`cmd/hufu` |
| F13 | 已有舊 JSON（含終端項目，以及第一筆為 `running` 的情況） | `GET /api/jobs` 合併顯示；未 ack 時佇列暫停；舊檔位元組不變（ack 情況除外） | `internal/webui` |

另外，現有測試要調整為等價的新語意版本並繼續保留：`TestPersonalWebTaskLifecycle`、`TestPersonalWebHistoryAndRequestGuards`、`TestInterruptedJobRequiresAcknowledgement`、`TestInterruptedJobBlocksOtherProjects`。

### 6.2 驗證流程（依 AGENTS.md）

1. 執行前檢查 `GOCACHE`、`GOMODCACHE`、`GOTMPDIR` 與 `/tmp` 的剩餘空間。保留既有 cache。UNIX socket fixture 要用 repo 既有的短路徑 helper。
2. 依序執行以下命令，重量級檢查不要並行：

```bash
git rev-parse HEAD && git status --short
mise exec -- env GOMAXPROCS=2 go test -p 2 -count=1 ./internal/webui ./internal/sqlmigrate
mise exec -- env GOMAXPROCS=2 go test -race -p 2 -count=1 ./internal/webui
mise exec -- env GOMAXPROCS=2 go test -p 2 -count=1 ./cmd/hufu -run '^(TestServe|TestWeb|TestInspectInvocation)'
mise exec -- env GOMAXPROCS=2 go test -p 2 -count=1 ./internal/team -run '^TestProviderQuota'
node --check internal/webui/static/app.js
mise run test
mise run vet
mise run lint
```

3. 若實作過程需要修改 §2.3 helper 以外的 `internal/team` 程式碼，就超出本規格範圍：停止實作並回報。

## 7. WP4：真實 Ollama Cloud 驗收與 PR 交付

### 7.1 前置

1. **建立分支**：
   - 從最新的 `origin/main` 建立 `feat/web-persistent-queue`。
   - 若 `origin/main` 已不是 `a5d4bbf7`，先執行 `git diff a5d4bbf7 origin/main -- cmd/hufu/servecmd.go internal/webui internal/team/provider_quota.go internal/workspace/lock.go internal/sqlmigrate`。有變動就先回頭核對 §1 的事實。
2. **WP0–WP3 的 §6.2 全部通過後**，才進行真實驗收。
3. **準備環境**：

```bash
SCRATCH=<session scratchpad 絕對路徑>
go build -o "$SCRATCH/hufu" ./cmd/hufu
export HUFU_STATE_HOME="$SCRATCH/state"          # 必須是絕對路徑；不碰 ~/.local/state/hufu
export HUFU_WEB_PASSWORD="$(openssl rand -hex 16)"
```

- 維持原本的 `HOME` 與 `~/.config/hufu/hufu.yaml`，不帶 `-m`／`--model`／`--worker-model`。模型依設定檔決定：
  - coordinator：`ollama/minimax-m3:cloud`
  - workers：`review` route
  - sidecar：設定檔指定的值
- 在 repo 根目錄執行 `"$SCRATCH/hufu" list --output json`，確認輸出含 `hufu-code-review`。
- 在 repo 根目錄以背景方式啟動 `"$SCRATCH/hufu" serve --port <空閒埠>`，log 寫到 `$SCRATCH/serve.log`。

### 7.2 驗收步驟

所有 API 呼叫都用 `curl -u "hufu:$HUFU_WEB_PASSWORD"`。寫入類請求要帶 `-H 'Content-Type: application/json' -H 'X-Hufu-Request: web'`。

1. **連續提交三筆**，每筆用新的 UUID：
   - Job A：`審查 commit dce4d81d 的變更`（1 個檔案，+52 行）
   - Job B：`審查 commit 701f9c02 的變更`（5 個檔案，+265／−26 行）
   - Job C：`審查 commit 5309483f 的變更`
2. **立刻取消 Job C**：`POST /api/jobs/<C>/cancel`。
3. **輪詢**：每 30 秒呼叫一次 `GET /api/jobs`，完整時間序列存到 `$SCRATCH/jobs-timeline.jsonl`。
4. **通過條件**：
   - 時間序列中，任何時刻 `running`＋`cancelling` 最多 1 筆。
   - B 在 A 進入終端狀態之後才開始 `running`。
   - C 是 `cancelled`，且 `invocation_id` 為空。
   - A、B 最終都是 `state=finished`，且 `invocation_id` 不為空。
     - `outcome` 可以是任何 canonical 值。
     - 必須與 `"$SCRATCH/hufu" results invocation --all-branches --team=hufu-code-review --output json -- <invocation_id>`（在 repo 根目錄、同一 `HUFU_STATE_HOME` 下執行）回報的 run outcome 一致。
   - 用 `GET /api/results?operation=invocation&id=<invocation_id>` 讀得到已保存的回應。
5. **重啟持久性**：A、B 都結束後，送 SIGTERM 給 serve，再用同一個指令重新啟動。
   - `GET /api/jobs` 的 id、state、outcome 必須和重啟前一致。
   - 不得產生新的 invocation。
6. **配額冷卻**：
   - 若過程中出現 `waiting`，記錄 `not_before`、喚醒時間，以及新的 `invocation_id`，並確認 `initial_invocation_id` 沒有變。
   - 若沒出現，在報告中註明「未觸發真實配額冷卻，該路徑只由 F09–F11 離線覆蓋」。
7. **選做**：若有瀏覽器自動化工具，開啟頁面截圖，確認狀態標籤與 Cancel 按鈕。

### 7.3 失敗處理與限制

- 真實執行只有 A、B 兩次，**不得自動重試**。
- 下列基礎設施問題要立即停止，並回報去機密的錯誤，**不得修改設定檔或改用其他模型**：
  - 認證失敗；
  - provider unavailable；
  - `decision-runtime` 的 systemone endpoint 無法連線。
- 任一 job 超過 2 小時仍未進入終端狀態：先停止 serve，再回報。
- 結束後：
  - 停止 serve；
  - 刪除 `$SCRATCH/state`；
  - 驗收證據（timeline、去機密的 serve log 摘要）留在 scratch 供 PR 引用；
  - 回報 build cache 與 scratch 的清理狀態。

### 7.4 PR 交付

1. **只 `git add` 本規格涉及的檔案**。repo 根目錄有大量 untracked 的 `*.json` 與 `recovered-results/`，**禁止** `git add -A` 或 `git add .`。`docs/tmp/` 已被 gitignore，不得提交。
2. **Commit 訊息**：Conventional Commit，例如 `feat(web): persist serve job queue and resume after provider quota cooldown`。
3. **Push 後用 `gh pr create` 開 PR**：
   - PR 描述依 `.github/pull_request_template.md`，含一個 `hufu-fix-evidence` 區塊，規則見 `docs/reference/fix-evidence.md`：

     | 欄位 | 值 |
     |---|---|
     | `kind` | `behavior` |
     | `cause_status` | `not_applicable` |
     | `regressions` | 列出 F01–F13 對應的測試 |
     | `checks` | 填入 §6.2 實際執行的命令與結果 |
     | `workflow.level` | `bounded_probe` |
     | `workflow.claim` | 依該文件的規則判定，不得用 `workflow_complete` |
     | `workflow.scope` | WP4 的兩個 code review |
     | `workflow.limitations` | 真實配額路徑是否觸發 |

   - 依文件要求說明「其他 agent team 如何使用此行為」：任何 team 都可透過 Web 排隊；冷卻續行不依賴特定 team。
   - 不得包含憑證或原始模型回應。
4. **不合併 PR**。等 CI 完成：
   - 失敗且在本規格範圍內：修正後 push。
   - 失敗但超出範圍：回報。
   - 最後回報 PR URL 與 CI 狀態。

## 本機驗證紀錄

在基線 `a5d4bbf7`，開放本機 TCP 與 Unix socket 後重跑全套測試，
`internal/team` 達到 30 分鐘套件上限，其餘套件通過。

WP0–WP3 的程式碼 `76070f30` 通過 §6.2 的全部檢查，包含 F01–F13、Web race、
JavaScript 語法檢查、`mise run test`、`mise run vet` 與 `mise run lint`。
最終全套測試重用未變更的 `internal/team` 套件結果，該套件先前以 1,774.603 秒通過。

## WP4 有限範圍驗收

驗收紀錄日期為 2026-12-01（UTC）。

以獨立 `HUFU_STATE_HOME`、原有 Ollama Cloud 設定與 `hufu-code-review` 執行。時間序列共 134 筆，輪詢中 `running` 與 `cancelling` 合計至多一筆。

| Job | Commit | 終端狀態 | Canonical outcome |
|---|---|---|---|
| A | `dce4d81d` | `finished` | `completed` |
| B | `701f9c02` | `finished` | `blocked` |
| C | `5309483f` | `cancelled` | — |

B 在 A 的 canonical 回應保存後開始。C 在啟動前取消，沒有 invocation。A、B 的 outcome 與 `hufu results invocation` 一致，Web 結果 API 可讀取相同回應。SIGTERM 重啟後，三筆狀態、outcome 與 invocation 關聯保持一致。

未觸發真實配額冷卻，該路徑只由 F09–F11 離線覆蓋。

測試結束後停止 serve 並刪除隔離 state。
