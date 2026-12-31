---
name: issue-to-pr
description: 實作並驗證 kjelly/hufu 的單一 Issue，建立或沿用指定 Draft PR 後交接。明確委派到 Ready 時才繼續送審。修正既有 Draft 用 pr-ready。
---

# Hufu Issue → PR

先讀共用流程 [`.agents/skills/hufu-pr-workflow/SKILL.md`](../hufu-pr-workflow/SKILL.md)。依委派終點選擇步驟。

- **實作至建立 Draft**：可實作、驗證、commit、正常 push、建立或更新一個指定 Draft。完成交付第 4 步即停止，不等後續 CI 或人工核准，不轉 Ready、不合併。
- **明確委派至 Ready**：完成 Draft 交付後才進入第 5 步。兩種委派都遵守禁止 push 等限制。

## 選定 Issue 與候選分支

1. 核實 Issue 開啟、需求及討論、關聯 PR、相依 Issue 和 base。查 GitHub 的關聯、PR 搜尋結果及候選分支，排除正在處理的同一範圍。續作時核實並沿用指定的同一個 open Draft，略過建立步驟。另有重複 PR 或狀態不符時停止並回報連結。既有 Draft 的修復交由 `pr-ready`。相依項先查證，只處理此 Issue。尚未合併的前置變更若阻擋修復，回報其連結與影響。
2. 以 live 目標分支（通常為 `main`）的 SHA 建隔離 worktree。新分支用 `issue/<number>`，使重跑能找到同一個 head。若同名遠端分支已存在，先查明歸屬與是否有未完成工作，再決定續跑或等待。
3. 驗證 Issue 的觸發條件、根因假設、支援範圍與可觀察的驗收條件。查受影響呼叫端及 Git 歷史，決定是否需要回歸測試與外部驗收。無法重現或範圍有歧義時保留證據，避免把診斷結果當作已完成修復。

### 舊案的驗收

依 [Bug-fix acceptance](../../../AGENTS.md#bug-fix-acceptance) 對照 Issue 內文與維護者後續決定。引用舊 run 或要求重驗同一情境，不代表必須找回舊資料。若明訂要救回指定舊案，單獨列出其驗收結果。實測與續跑都須遵守原有授權範圍。

舊紀錄缺失時，在受影響的邊界用去識別化樣本、合成案例或新執行驗證修正前後的行為。PR 分列可證實的結果、仍未知的歷史原因及待驗項目。缺少舊紀錄本身不阻擋交付。若仍缺必要實測、完整性或復原保證的證據，保留未驗收狀態，依委派範圍交接。

## 實作與交付

在乾淨候選版本依共用交接規則執行 `mise run validation-status` 和 `mise run validate`。若只有 live base 前進，改依[HEAD 固定時的 base 變動](../hufu-pr-workflow/SKILL.md#head-固定時的-base-變動)補驗。PR 說明列出版本、實際命令、沿用與補驗的範圍及缺口。工具不可用時逐項執行原有命令。

1. 單一 writer 在隔離分支實作，涵蓋根因及相應回歸。依共用流程先核對整合條件，再驗證候選 commit，安排獨立 reviewer 審查完整 diff 與驗收證據。修正證實的阻擋項後，針對新 commit 重驗並更新審查。
2. push 前重新查 Issue、現有 PR、遠端分支與 base tip。範圍、base 或 head 移動時重新驗證，再做正常 push。建立 PR 前再查該 head/base 是否已有 PR，避免重跑或併行操作重複建立。命令逾時後先查遠端實際狀態。
3. 明確建立 **Draft PR**（例如 `gh pr create --repo kjelly/hufu --draft`，明確給定 base／head）。PR 說明包含 Issue 連結（完整交付時用 `Closes #N`）、根因或需求、改動、驗證和限制，以及適用的 fix evidence。讀回 PR 確認編號、draft、head 與 base。
4. 依[本機驗證交接](../hufu-pr-workflow/SKILL.md#本機驗證交接)保存已通過的結果，核對推送版本並回報尚缺項目。回報 PR URL、讀回的 Draft 狀態、head／live base SHA、本機檢查與獨立審查結果、目前 CI 狀態及缺口。未完成項目標為待確認。
5. **僅限委派至 Ready**。讀取專案的 `.agents/skills/pr-ready/SKILL.md`，依其驗證及 Ready gate 完成同一個 Draft。CI 失敗時查看原始 job 診斷並修正範圍內的問題。若必要驗證、獨立審查或權限尚缺，保留 Draft 並回報阻礙。轉 Ready 後讀回狀態及 SHA。這個流程在同一個 PR 停止，合併由 `pr-review-merge` 處理。
