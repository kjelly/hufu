# FD.io VPP 啟發的多代理排程改善計畫

> Status: draft
> Authority: reference
> Verified-Commit: `3c4c3fab50f2a225eb538f49735b3d3743fe6652`
> Supersedes: —
> Superseded-By: —

## 導入位置與目標

在 `kjelly/hufu` 內分階段導入。Hufu 已有 DAG（有向無環圖，定義工作依賴）、容量控制、持久化執行狀態及可驗證的結果交接。第一個實作 PR 建立排程基線，量測 queue wait（就緒到取得執行許可的時間）是否足以解釋長尾延遲。後續優先處理有界排隊、上下文親和性和可恢復的派工。

| 既有邊界 | 本計畫接點 |
| --- | --- |
| [DAG scheduler](../../internal/team/dag_scheduler.go) | 保留依賴、去重、資源宣告、重試和取消語義，在 ready task 選擇點加入觀測及候選排序 |
| [Task capacity](../../internal/team/dag_capacity.go) | 保留等待時讓出 slot、繼續工作前重新取得 slot 的行為，分開計量首次派工與重新取得容量 |
| [Execution runtime](../architecture/execution-runtime.md) | 沿用既有 execution target、provider admission、frozen policy 與 receipt。排程只在合格候選間排序 |
| [Runtime store](../../internal/runtimestore) | 用既有執行事件與 checkpoint 重建派工狀態，沿用 task occurrence 和 attempt identity |
| [Workset](../architecture/workset.md) 與 [結果交接](../../internal/team/result_collection_handoff.go) | 工作集分批進入就緒視窗，交接沿用既有 artifact、digest、結果契約及 receipt |

## 從 VPP 對應到 Hufu

VPP 將封包組成向量，交由 packet processing graph（封包處理圖）逐節點處理。在多 worker 配置中，流量可按入口雜湊分散至不同佇列與 worker。對 Hufu 而言，值得驗證的是相同處理階段能否攤銷開銷，以及保留上下文局部性是否能減少交接與重建成本。[FD.io 處理圖](https://docs.fd.io/vpp/25.02/aboutvpp/extensible.html) · [FD.io 軟體架構](https://docs.fd.io/vpp/24.02/developer/corearchitecture/softwarearchitecture.html)

| 概念 | Hufu 的應用 |
| --- | --- |
| Processing graph（處理圖） | 沿用 DAG 與既有執行契約，依賴滿足後再進入候選視窗 |
| Bounded queue / backpressure（有界佇列／背壓，容量不足時讓上游延後） | 限制就緒視窗的大小，在 fan-out 邊界分頁供給。容量飽和時保留工作與原因，待容量、取消或期限事件處理 |
| Worker / context affinity（工作器／上下文親和性，優先重用相容的上下文） | 在已獲授權且可用的候選間，優先重用相同工作區、相容 execution target 和同一上下文 lineage。沿用既有 provider binding 與 fallback 規則 |
| Run-to-completion（單段處理完整結算） | 以 attempt 的執行、結果驗證與持久化結算作界線。工具等待期間沿用現有讓出／重取容量機制 |
| Adaptive batching（依負載調整的批次處理） | 先試同類唯讀工作，如索引查詢、摘要驗證或 metadata 讀取。每個 task 保有獨立身分、結果、取消與錯誤 |

## 交付順序

| 階段 | 變更 | 驗收 |
| --- | --- | --- |
| 0 · 觀測基線 | 記錄依賴滿足、取得許可、attempt 開始、結果提交和交接完成。分開 dependency wait、queue wait、provider capacity wait、cooldown、執行時間與 handoff 時間，避免重複計時。以既有 inspect／telemetry 導出聚合值 | 相同的 scripted workload 可重跑。低載、突發 fan-out、慢 provider 與資源衝突皆可辨認主要等待來源 |
| 1 · 有界派工與恢復 | 在既有 scheduler 設定 per-run 就緒視窗，區分它和實際執行併發上限。先維持當前候選順序，超出視窗的工作由既有 DAG／workset 狀態續供。記錄影響恢復的排程決策與理由，由既有 journal／checkpoint 重建 | 佇列深度符合設定上限。飽和時工作完整保留。取消後停止新增派工並收束現有 attempts。重啟後可從原 occurrence 續行，已確認的副作用無重複執行 |
| 2 · 親和性與交接 | 在相容候選間用 bounded wait 加權親和性，以穩定 ID 打破同分。超過等待上限後可選擇其他合格候選。明確驗證收件者的執行契約、來源 digest、receipt 與工作區範圍 | 冷／熱上下文皆可重跑比較。熱上下文能驗證實際使用的來源。慢 worker 的存在不會讓其他合格候選飢餓。無效或過期交接由既有政策處理 |
| 3 · 批次試驗 | 以顯式 opt-in 對相同 scope、資料版本與可安全合併的唯讀操作啟用微批次。限制筆數及最長等待，逐項映射結果。若候選策略出現第二種實作，再從現有選擇點抽出小型 scheduler interface | 低載沒有可觀察的批次等待回歸。突發負載下量測每成功任務成本或吞吐改善。部分失敗、重試與取消可逐項驗證 |

### 排隊與重啟契約

- 以 scheduler goroutine 當派工順序的擁有者。以既有 durable lifecycle 判定是否需要重試、對帳或等待。排隊本身不消耗 attempt 次數或預留模型 token。
- 明確區分相依未滿足、已就緒、等待容量與已取得執行許可。只有取得執行許可後才可開始執行。瞬時佇列深度屬觀測資料，會影響恢復的判定須能由已提交的事實重建。
- 恢復時維持既有的 target、授權、資源宣告和 receipt 邊界。已送出且結算未知的外部動作先依既有 recovery contract 對帳。
- 設定回退以 run 為界。關閉新排序或批次後，新 run 回到現行行為。續行中的 run 由凍結的執行政策與相容的事件讀取邏輯處理。

## 基準與上線判定

固定任務集、provider fixture、併發上限與輸入版本，成對比較現行排程與候選策略。測試涵蓋線性依賴、寬 DAG、慢 provider、資源衝突、取消、crash/restart、交接資料缺失及批次部分失敗。離線故障注入驗證契約。真實模型成本與上下文重用效益需以另行量測的資料驗證。

| 指標 | 比較方式 |
| --- | --- |
| Queue wait、handoff latency、端到端 latency | 各報 P50／P95 及樣本數，依負載、等待階段及實際 provider 分組 |
| 深度、飽和時間與公平性 | 記錄就緒視窗峰值、超限事件、最長等待與各候選的執行分布 |
| 上下文重用與成本 | 報相容候選的重用次數、重建數量、每成功任務的輸入 token／成本，並記錄可得的 cached tokens |
| 正確性 | 檢查結果契約、依賴、授權、取消後派工、未處理任務和副作用重複執行。正確性 fixture 必須全數通過 |

階段 0 先取得變異和瓶頸資料，供各後續實作 PR 設定量化門檻。候選功能先用離線 fixture 驗證，再以 shadow（旁路比較，只記錄候選決策）評估行為差異，具備實際效益後才啟用 opt-in。若多個專案實測可共用同一排程契約，或有明確的獨立部署需求，再評估將排程策略抽成獨立模組。
