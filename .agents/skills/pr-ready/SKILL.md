---
name: pr-ready
description: 修正 kjelly/hufu 的單一既有 Draft PR，處理已證實的 review、回歸及 CI 問題。獨立審查並驗證同一版本後轉 Ready for Review。用於修到可以送審或取消 draft，合併交由 pr-review-merge。
---

# Hufu Draft PR → Ready

先讀共用流程 [`.agents/skills/hufu-pr-workflow/SKILL.md`](../hufu-pr-workflow/SKILL.md)。請求執行本流程時，操作範圍為指定 Draft 的修正、commit、正常 push、更新 PR 說明及轉 Ready。使用者的唯讀、禁止 push 或保留 Draft 等限制優先。

## 修復與重驗

先查[歷史回歸注意事項](references/merge-cautions.md)，按本 PR 變更選用。

1. 核實 PR 仍是 open Draft 且 head 可寫。已 Ready、closed 或 merged 則回報現況。讀完整 diff、Issue、reviews、所有未解決 threads 和 CI。對每個 review 意見記錄證實／反證／缺少證據、觸發、根因、修正及回歸。不同意時保留具體反證供審查者確認。
2. 從核實的 PR head SHA 建隔離 worktree。若有 conflict、PR 與 live base 修改同一檔需驗證整合，或分支規則要求更新，正常合併 live base，重新核對整體 diff 與回歸，再驗證合併結果。fork 同樣只寫回核實的 head。修正根因，不跳過測試或放寬驗收。
3. 將修正凍結成候選 commit，針對完整 diff 執行 Hufu 驗證與獨立審查，記錄候選 head 與 live base。正常 push 後讀回 SHA，更新 PR 說明中的行為、證據、已驗證的相關歷史回歸與限制。只有具修復證據且獲授權時才處理相應 review thread。未解除的 changes requested 交由原 reviewer 重審。

## CI 跟進與轉 Ready

### tmux-ai CI 交接

- 派工訊息含 `tmux-ai CI handoff` 和本輪的 `handoff.json` 路徑時，可把 Draft 的 CI 等待交給 runner。只接受這次派工提供的路徑。一般 `/pr-ready` 呼叫按下方的 CI 跟進步驟自行監看。
- 先處理喚回訊息，再看這輪的新交接路徑。收到 CI 通過時，核對 PR 仍是同一個 open Draft、head 與 live base 對應原有證據，接續 Ready gate。收到失敗時，按下方步驟診斷和恢復。若 runner 回報版本變動，重做受影響的驗證與審查。已通過的同一組 checks 直接進入 Ready gate；若重跑同一 SHA，先確認新 attempt 已出現在目前 PR 的 checks，才再次交接。
- push 並讀回 head、更新 PR 說明、完成本機驗證和獨立審查後，若唯一剩下的工作是等 Draft 上會執行的 CI，先把同一 PR 的 `headRefOid`、`baseRefOid` 與已核實的 head、base repo 分支 tip 比對。兩者一致時才交接。head 或 live base 變動時，重新核對受影響的證據。若 `baseRefOid` 與 base repo 分支 tip 不一致，依下方流程自行監看。
- 交接檔格式為 `{"head_sha":"<已核實的 PR head SHA>","base_sha":"<已核實的 live base SHA>","checks":["CI / ci-success"]}`。`checks` 只列在同一 head／base 上只會有一筆結果的必要 checks，名稱按 GitHub `statusCheckRollup` 使用 `workflowName / name`、無 workflow 的 `name` 或 `context`。runner 會把同名項目一律視為 pending，不會喚回。`CI` 只在 `pull_request` 預設事件執行，`CI / ci-success` 也會執行 `check-fix-evidence.py --refresh-pr`，可以交接。`Fix evidence / fix-evidence-current` 在編輯 PR 說明和轉 Ready 時會於同一 head 新增 run，不列入交接，改在 Ready gate 核對最新 run。若列入的 check 已有同名項目，或交接後仍會新增同名 run（例如同一 head 被 close 後 reopen），依下方流程自行監看。若等的是只有轉 Ready 後才會啟動的 check，依下方步驟回報依賴。
- 寫到交接檔同目錄的暫存檔，再以 rename 原子發佈。保留候選版本和證據供喚回時核對，隨即回到輸入提示，讓 runner 接手輪詢。操作 Ready 仍須完整通過下方 gate。

### CI 監看、診斷與恢復

1. **輪詢到期時重新診斷。** 每次有界等待後，重讀 PR、同一 head／live base 的 run、job、step 與 annotations。CI 仍可觀察且尚在執行時，向使用者回報剩餘 checks 並繼續監看；超過預期時間或 job 設定上限時也依 GitHub 實際狀態判定。遇到使用者指定的停止條件、需要人工處理、必要 CI 只在 Ready 後執行，或經查證已無法取得必要證據或推進時，才以 `DRAFT-BLOCKED` 回報。附上候選 head／base、run／job 連結、最後狀態與續跑所需條件。
2. **CI 失敗、取消或逾時後診斷並恢復。** 被同一 head 較新 run 取代的 concurrency 取消不算失敗，改看最新 run。其他情況讀取 job 日誌、steps、annotations 和可用 artifacts，記錄已確認的原因與缺少的證據。修正範圍內已證實的根因後，重驗及補審受影響結果，再等新版本 CI。證據支持 runner 或外部服務的暫時性問題時，在既有授權內有界重跑受影響的 jobs，核對 run attempt 並等結果。遇到同一失敗時查 fixture／環境差異；查無新證據且無法再推進時，回報具體阻礙。
3. **通過 Ready gate 後立即完成轉換。** 操作前重讀 head、live base、Draft 狀態、reviews／threads、checks 與 rules。條件齊備時呼叫對應 connector 或 `gh pr ready <number> --repo kjelly/hufu`，再讀回同一個 open PR 的 `isDraft=false`，核對 head／base 一致。若轉 Ready 觸發新 checks，等結果並重讀 PR。若 CI 自動轉回 Draft，記錄失敗的 run，回到修復流程，等當前版本的必要 checks 通過後再次轉 Ready。發現新的確認阻擋項時先重讀狀態，仍是 Ready 且獲授權時才轉 Draft。

## Ready gate

- 仍是同一個 open Draft。獨立 review 與必要本機驗證對應當前 head／live base，完整涵蓋驗收，沒有已確認的阻擋缺陷或未解決實質 thread。單純等待 Ready 後才適用的人工核准可進入 review，已要求的實質修正需先處理。若規則另有明確的 Ready 前置條件則依規則。
- 當前候選的 `ci-success`、適用的必要 jobs 與 branches 規則要求的 checks 結果通過，無未處理 conflict。非文件豁免時 `fix-evidence-current` 也須通過：不論 rollup 有幾筆，以同一 head 最新建立的 run 判定，且其 workflow run `created_at` 不早於 GraphQL `pullRequest.lastEditedAt`（不要用 `updatedAt`）。其他同名 checks 以同一 head 最新建立的 run 判定。CI 缺失、未知、失敗或尚未結束時保留 Draft。若必要 CI 只能在 Ready 後執行，回報具體依賴。
- 回報 `READY`、`DRAFT-BLOCKED` 或實際遠端狀態、候選 SHA、checks 與阻礙。此步驟結束於 Ready，人工核准與合併由下一階段判定。
