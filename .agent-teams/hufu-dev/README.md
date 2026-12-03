# Hufu Development Team

hufu-dev 由兩位唯讀 specialist、一位 implementation writer 與一位唯讀 verifier 組成。四個 worker 必須依各自的 result-contract 提交 structured_payload；schema 合法性只保證欄位形狀，不證明命令曾執行。完成仍受 canonical status、獨立 verifier 與 blocking test/vet/lint acceptance 約束。

## 修正 PR 的 review 意見

在你信任、且已 checkout 到 PR 最新 HEAD 的 Git 工作樹根目錄執行。啟動修正前，追蹤檔和暫存區須乾淨。
Hufu 會保留原有的未追蹤檔案。
使用可信的團隊定義、Hufu 和 Git 設定，
並準備已登入的 `gh`、Git 和 mise。把 `123` 換成 PR 編號，也可以貼上 GitHub PR 網址。

```bash
hufu run --team hufu-dev --new "修正 kjelly/hufu#123 的 review 意見"
```

Hufu 會核對本地 HEAD，讀取未解決的行內討論與已提交的 review 內文，並將確認需要的
改動留在工作目錄。獨立 verifier 會根據 Git 差異、新增檔案的內容及 Git 轉換前的文字逐項檢查。
可用 `git diff HEAD` 檢視差異，並以 `git status --short` 查看新增檔案。
發布前由操作者執行 `mise run test`、`mise run vet` 和 `mise run lint`，並決定是否提交、推送及回覆 GitHub 討論。

目前支援 `kjelly/hufu` 自家分支上仍開啟的 PR。建議用專用工作目錄避免混入其他修改。
本地 HEAD 不符、GitHub 取證期間 PR 版本變動，或 review 資料讀取不完整時，
Hufu 會在修正前回報原因。工作目錄須能載入包含此功能的 `hufu-dev` 團隊定義。

## Context artifacts：離線 fixture 的範圍

Bundled team.yaml 沒有啟用 context-artifacts。以下是臨時 team copy 可使用的完整測試政策，不是預設配置變更或上線指令：

```yaml
context-artifacts:
  enabled: true
  min-bytes: 51200
  preview-bytes: 8192
  max-artifact-bytes: 1048576
  max-read-bytes: 32768
  max-artifacts-per-attempt: 32
```

大小以完整、遮罩後且包含 exit footer 的 UTF-8 capture bytes 計算。成功發布需要授權的 view、支援的工具及執行路徑、durable journal 與剩餘配額；不會增加任何角色的權限。

| 完整輸出大小 n | 既有行為 |
|---|---|
| n ≤ 8192 | 不 offload；仍可能被既有單行／行數限制截斷 |
| 8192 < n ≤ 51200 | 只有既有輸出會截斷時才 offload |
| 51200 < n ≤ 1048576 | 符合其他條件時 offload，提供 preview 與 opaque reference |
| n > 1048576 或配額用完 | 回退既有有界輸出，沒有完整 artifact reference |

Bash 的既有限制包含 2000 lines、50 KiB 與單行 2000 runes；例如 6000-byte 單行低於 preview 下限，仍會截斷且不保存完整 artifact。不能宣稱啟用後所有命令輸出都可完整取回。

合法 reference 可由 view 按 byte range 讀取，每次最多 32768 bytes，直到完整重建。SHA256 與 byte size 對應完整遮罩內容；不包含遮罩前秘密。Reference 不是一般路徑、task ID 或命令執行證明。

Offload 保留原本的 IsError／exit code。超限、保存失敗或 journal append 失敗時不重跑命令，也不暴露未接受的 reference。無 view、closed tool sequence、asserted result-contains 或不支援的 source 均維持原路徑。缺失、損壞與越權讀取應拒絕，不能改讀別的路徑補造內容。

若必要驗證內容已截斷而不可取得，worker 應回報 unverified／partial／blocked 與 gaps，不能聲稱已讀完整證據。這是 worker 指示；fallback 本身不會自動讓整個 task 失敗，沒有新增 runtime 強制 gate。程序重啟後 attempt-local reference 的可用性沒有本輪恢復保證，未驗證時應標 unavailable。

## 固定測試與限制

只在臨時 fixture 啟用設定；不需要 Ollama、API key、Playwright 或歷史 workspace：

```bash
go test ./internal/team -run '^Test(ContextArtifact|ContextArtifacts|BashOutputOffload|BashSmallLongLineHonorsLegacyFallback)' -count=1
```

[大小邊界回歸](../../internal/team/context_artifact_boundaries_test.go) 覆蓋 preview／min／cap 等於與相鄰值，並使用 production view 重建頭、中、尾及完整 digest。[capture tests](../../internal/team/context_artifact_capture_test.go)、[service tests](../../internal/team/context_artifact_service_test.go) 與 [policy tests](../../internal/team/context_artifacts_policy_test.go) 保留拒絕、配額、發布失敗、來源限制及 snapshot drift 的既有案例。

整合測試 `TestHufuDevWorkflowStructuredHandoffAndArtifacts` 另外以相同 fake-worker 任務切換臨時設定，檢查結構化交接、完整讀回及超限 fallback。此離線覆蓋不代表真實模型品質、成本、延遲或實際 Codex／瀏覽器輸出的相容性已驗證。

回滾 fixture 時恢復舊 team 定義並使用新的臨時 session；既有 session 遇到設定／schema 漂移會拒絕恢復。不要覆寫歷史事件、payload 或 artifact。配置細節見 [agent format](../../docs/reference/agent-format.md)。

## 實作缺口逐項核對

verifier 的 `implementation_gap_assessments` 對已接受 implementation `/gaps` 逐項回報 `addressed`／`unresolved`／`unverified`。runtime 複製原始缺口與身份；worker 提交 issued-key object，儲存形狀是 array。來源可由直接依賴或明確 `evidence_from` 交付；缺少來源不等於空清單。這不取代獨立檢查、命令退出碼與 blocking acceptance。

變更 schema 後使用新的 session；不要修改歷史 payload 或略過 policy drift 驗證。
