# DAG 派工掃描改善計畫

> Status: active
> Authority: reference
> Verified-Commit: `3c4c3fab50f2a225eb538f49735b3d3743fe6652`
> Supersedes: —
> Superseded-By: —

**目標：** 在大量獨立任務依輸入順序取得有限執行名額時，減少排程器重複檢查已派工項目的次數。先交付可重跑的離線基準，再用同一組輸入驗證優化。下列數字是驗收條件，尚未實測。

**執行方式：** coding agent 按順序完成兩個可獨立提交的工作。使用 Go `testing`、既有 scripted worker 與本機暫存工作區；不需要模型、憑證、外部服務或人工評分。遵循 [開發規範](../../AGENTS.md) 與 [修正證據流程](../reference/fix-evidence.md)。

## 設計與限制

[Go function: launchReady](../../internal/team/dag_scheduler.go) 每次從頭按輸入索引尋找 `TaskPending`，略過依賴未滿足或資源衝突的工作，拿不到 team slot 就返回。若每輪只釋放一個名額，下一輪又會走過同一段已派工項目。這是掃描成本；不能從掃描次數推論模型延遲、排隊時間或整體記憶體用量。

只在單一 `dagScheduler` 保存掃描下界 `pendingFrom int`。任何時刻都須滿足 `0 <= pendingFrom <= len(states)`，且 `states[:pendingFrom]` 沒有 `TaskPending`。下界可以偏小，不能越過仍待派工的任務。這比另建就緒佇列少一份必須與依賴、重試同步的狀態，代價是隊首長期受阻時仍可能全表掃描。

- 只有 scheduler goroutine 更新下界。新建或恢復時從零開始，不寫進事件、checkpoint 或 receipt。沿用 [工作集恢復](../../internal/team/workset_queue_recovery.go) 與 [執行契約](../architecture/execution-runtime.md)。
- 保留原有取消與 drain 檢查、依賴與 `OrderAfter`、資源、預算、反覆失敗保護、slot 取得及釋放順序。下界只決定從哪裡開始找，不能授予執行權。保留 [容量讓出與重取](../../internal/team/dag_capacity.go) 的喚醒行為。
- 不改任務建立、持久化、授權、併發上限或公開設定。正確性以同一事件序列下的**取得許可索引序列**與最終任務狀態判定，不能用 goroutine 開始或完成順序代替。

## 工作一：建立離線對照組

檔案均相對於 `internal/team/`。新增 `dag_scan_test.go`、`dag_scan_benchmark_test.go`，沿用 [測試工廠](../../internal/team/coordinator_fixture_test.go) 的 `newTestCoordinator` 和 `scriptWorker`。

- [ ] 在 `TestDAGScanOrder` 寫表格案例。以固定事件逐步驅動 `launchReady`、`handleEvent`，用 channel 控制完成時機，逐步比較 scheduler 的 `states` 與 `teamSlots`。每步最多新增一個許可；多名額案例先占用其餘名額。用測試 deadline 防止掛住，不靠 sleep 猜順序。先跑下方聚焦指令，確認原版符合表中語義；不符時記錄最小反例並停止優化。

| 事件序列（索引從 0 起） | 必須觀察到 |
| --- | --- |
| 空批次、全數已結算、名額已滿後再釋放 | 不越界；飽和期間無新許可，釋放後先派最小合格索引 |
| 0 依賴 2，1、2 獨立；另測 0 僅 `OrderAfter` 2 且 2 失敗 | 成功路徑為 1、2、0；順序限制在 2 結算後解除，真正依賴失敗則不派 0 |
| 已執行的 0 持有 X，1 也需要 X，2 獨立 | 有空位先派 2；0 釋放 X 後 1 可派，不得永久略過 |
| 唯一名額由工具等待讓出，另一任務取得後結束 | 喚醒能派新工作，原任務重取名額後繼續，沒有第二次派工 |
| 完成事件已緩衝時取消，另測進入 budget drain | 收束已取得許可的工作，不啟動下游或重試，保留未執行工作 |

- [ ] 寫 `BenchmarkDAGScan`。在 `_test.go` 保留固定的從零掃描參考實作，逐項讀取狀態並計數；以手算案例先驗證計數：`N=4`、一個名額、四輪各取第一個 pending 後立即停止，參考值為 `1+2+3+4=10`。此為隔離掃描成本的合成案例，實際 `launchReady` 尚會檢查下一候選是否有名額。
- [ ] 以 `N=32,1024,4096` 各跑兩種固定序列：`wide` 每輪將首個 pending 改為 in-progress；`blocked` 永遠保留索引 0 為 pending、每輪派下一個。每次 benchmark iteration 重設同一塊狀態陣列，各跑至可派項目耗盡，不加末尾空掃。輸入配置放在計時外；兩組均回報 `ns/op`、`B/op`、`allocs/op` 和每次完整序列的 `visits/op`。一次 visit 指掃描為判斷 pending 而讀取一個索引，含被跳過者。
- [ ] 跑聚焦測試及基準，保存 SHA、Go 版本、CPU、指令、原始結果與各組中位數到該次實作 PR。基準須重現 `wide` 的 `N*(N+1)/2`；若不符先修正 fixture。提交 `test(team): baseline DAG dispatch order and scan cost`。

## 工作二：跳過已確認沒有 pending 的前綴

修改 `dag_scheduler.go` 與工作一的兩個測試檔。先加測試，再改實作。

- [ ] 在 `TestDAGScanPrefix` 驗證每次派工及重排後的下界不變式；在 `TestDAGScanRequeue` 先派完低索引，再讓它透過同任務 retry、祖先 reset wave、進行中延後 reset、checkpoint replan／escalate 回到 pending。確認低索引先於較高的合格工作再度取得許可。另測 transition 寫入失敗不產生新派工、恢復時從零重建且不重跑已完成工作。先以固定從零的下界執行，確認 `wide` 的前綴推進斷言失敗。
- [ ] 在 `dagScheduler` 加入零值可用的 `pendingFrom`。將 `launchReady` 的迴圈改為從下界起跑，仍逐項檢查取消。遇到非 pending 且 `i == s.pendingFrom` 才將下界加一；成功改為 in-progress 後同樣處理。遇到仍 pending 的受阻項目，只前進本輪局部索引。不得因名額不足跳過該候選。
- [ ] 用 `func (s *dagScheduler) advancePendingFrom(i int)` 封裝上述單步前進條件，只在呼叫端已知該項不是 pending 時呼叫，不重讀狀態。用 `func (s *dagScheduler) rewindPendingFrom(i int)` 將下界降至 `min(s.pendingFrom, i)`。逐一核對 `s.states` 寫入點，包含 `deferWorksetBudgetAdmission`、`handleEvent` 從持久狀態回填及 `resetTaskWithRemediation`；每次實際回到 pending 後、下一次掃描前回退。保留原 transition 成功條件與失敗處理。
- [ ] 在同一基準加入 `prefix` 組，每次完整序列開始時將下界歸零，每輪從實際 `pendingFrom` 起掃，呼叫正式的前進方法。兩組共用相同的狀態轉換與計數方式。用無計時的表格測試逐輪比對參考組的選取結果、最終狀態及 visit 門檻；驗證正式 `launchReady` 確實推進並在受阻處停住下界。
- [ ] 依序跑下方檢查。全部達標才提交 `perf(team): skip non-pending DAG dispatch prefixes`。若不達標，只交付工作一及失敗案例與數據，不放寬門檻或改變派工語義。

## 驗收與重跑

從 repo 根目錄依 `AGENTS.md` 檢查磁碟及快取空間，保留原有路徑。每個工作都跑前兩條；每次程式碼交付前依序跑其餘檢查。確認輸出含目標測試與基準，不能把零個案例當作通過。

```bash
mise exec -- go test -p 2 -parallel 4 ./internal/team -run 'Test(DAGScan|DAGScheduler|WorksetQueue|DAGAntiThrashing)' -count=1 -v
mise exec -- go test -p 2 -parallel 4 ./internal/team -run '^$' -bench '^BenchmarkDAGScan$' -benchmem -count=5
mise exec -- go test -race -p 2 -parallel 4 ./internal/team -run 'Test(DAGScan|DAGScheduler|WorksetQueue)' -count=1
mise run test
mise run vet
mise run lint
```

| 判定項目 | 通過條件 |
| --- | --- |
| 行為 | 表格案例與既有測試全通過，race 無告警，無重複許可、遺失任務或取消後新派工 |
| 掃描工作量 | `wide` 各尺寸 `prefix` 至多 `2*N` 次 visit；`blocked` 不超過參考組加 `N` 次 |
| 實際耗時 | 同次執行各組五次中位數相比，`wide` 的 1024、4096 均較快；32 與所有 `blocked` 組的 `ns/op` 不高於參考組 110% |
| 分配 | 同尺寸同序列 `prefix` 的 `allocs/op` 與 `B/op` 均不增加 |

把每組兩種實作的數字並列，附上未通過的項目。只報告離線掃描工作量與耗時；這些結果不能證明整體任務更快。
