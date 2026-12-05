# 臺灣加權指數次一交易日預測

`taiex-forecast` 先平行研究公開新聞、交易日曆與市場訊號，並用證交所收盤行情核對已授權的過往預測。預測 agent 依三份已保存的結構化研究輸出繁體中文報告，包含資料截止時間、四類機率、判斷依據與本次採用的復盤經驗。

## 開始使用

團隊沿用 [web-research 的搜尋與快照流程](../../web-research/docs/README.md)。內建 `web_search` 使用 `OLLAMA_API_KEY` 搜尋公開來源。三個研究角色各使用一個 Chrome CDP 分頁，先開頁再擷取文字快照。請準備可用的 Hufu 模型及可連線的本機 Chrome CDP（預設連接埠 9222）。團隊預設採用和 web-research 相同的模型，可透過 Hufu 的模型旗標覆寫。建議以獨立 Chrome profile 啟動 CDP，例如：

```sh
chromium --headless --remote-debugging-port=9222 \
  --user-data-dir="$(mktemp -d)" about:blank
```

從 Hufu repo 根目錄執行。以臺北時間的執行當下作為截止時間，建議在證交所發布正式收盤資料後執行。

```sh
hufu team validate --team taiex-forecast
hufu team lint --team taiex-forecast
hufu run --team taiex-forecast --route team --dry-run -- \
  "以 $(TZ=Asia/Taipei date '+%Y-%m-%dT%H:%M:%S%:z') 為資料截止時間，預測下一個交易日。"

hufu run --team taiex-forecast --route team -- \
  "以 $(TZ=Asia/Taipei date '+%Y-%m-%dT%H:%M:%S%:z') 為資料截止時間，預測下一個交易日。"
```

日期以[臺灣證券交易所開休市資料](https://www.twse.com.tw/zh/holidaySchedule/holidaySchedule)為準，假日會順延到下一個交易日。以基準交易日官方收盤到目標交易日官方收盤的漲跌幅分類。

| 預測類別 | 實際漲跌幅 |
| --- | --- |
| 大漲 | 超過 +4% |
| 漲 | 大於 0%，且不超過 +4% |
| 跌 | 小於 0%，且不低於 −4% |
| 大跌 | 低於 −4% |

預測報告的四類機率為整數百分點，合計必須為 100%，所選類別的機率必須等於最高值；多個類別並列最高時，選其中任一類皆可。Hufu 在接受預測結果前依結果契約的 `x-hufu-distributions` 檢查這兩項條件，不符時退回並指出 `/probabilities` 或 `/category` 欄位，讓預測角色修正後重送，無效機率不會進入已接受結果或最終報告。

實際平盤另行記錄。盤中、缺少官方基準收盤或交易日曆、缺少截止前可核對的新聞時，報告會標記證據不足。搜尋摘要只用來找來源，報告的證據附錄由 Hufu 從符合快照引文驗證的研究結果產生。來源能否支持主張、公布時間與市場解讀仍由各角色判斷。

## 帶入過往預測

復盤 agent 只讀取 runtime 授權交付的過往預測，不會自行搜尋歷史。未帶 `--inherit-result` 時，本輪回報無歷史樣本。要復盤過往預測，先查詢有效結果 ID，再以可重複的 `--inherit-result reflection=<完整 ID>` 逐筆指定。延續時使用同一 workspace，省略 `--new`。若前一輪未完成，先用 Hufu 的恢復指令處理該執行。

```sh
hufu results list --team taiex-forecast --agent forecaster --status done --limit 8
hufu results show "$RESULT_ID" --team taiex-forecast --payload

hufu run --team taiex-forecast --route team \
  --inherit-result "reflection=$RESULT_ID" -- \
  "以 $(TZ=Asia/Taipei date '+%Y-%m-%dT%H:%M:%S%:z') 為資料截止時間，先復盤，再預測下一個交易日。"
```

復盤以官方基準和目標收盤重算報酬，並按目標日去重。尚未收盤、資料不足或回溯模擬的紀錄不計分。每筆結算在 `closes` 分別記錄基準日與目標日的日期、官方收盤，以及對應的來源引文；同一份證交所快照涵蓋兩日時可共用來源。缺少或無法查核任一收盤的結算會降為未查核，預測 agent 不會採用。研究與預測結果目前使用 `research-v2` 和 `forecast-v3` 契約（`forecast-v3` 只在 `forecast-v2` 之上加入機率合計與最高類別檢查）；先前以 v1 保存、僅有文字的結算仍依原契約讀取，不會從文字回推收盤，缺少的結構化數值由之後的復盤重新查證。每輪保留原始預測和復盤的來源，後續可透過 [Hufu 歷史結果指令](../../../docs/guides/historical-results.md) 查詢。

需要每日排程時，由主機排程器在臺北時間盤後呼叫 Hufu，每次指向相同 workspace 和分支，先以 `hufu results list` 取得要復盤的結果 ID，再以 `--inherit-result` 帶入。固定資料截止時間並保留完整歷史，可再檢驗命中率和概率校準。

## 從舊版契約升級

Hufu 會在分支上凍結各 agent 的結果契約。曾以 `research-v1`／`forecast-v1` 或 `forecast-v2` 執行的 workspace 換用目前契約後，直接在原分支執行（包括帶 `--inherit-result`）會在呼叫模型前停止，錯誤列出 `result_contracts[...]` 的 `id` 與 `schema_sha256` 變更。`--new` 會另起新的 session root，不能搭配 `--inherit-result`，新 root 也看不到舊 lineage 的結果，因此不適合用來升級。

要在同一 workspace 繼續復盤舊版預測，先確認前一輪已結束（未完成的執行先用 Hufu 的恢復指令處理），再從目前分支建立 derived new-task fork。新分支的第一個請求採用目前契約，並沿用父分支 lineage，因此仍可查詢並授權舊版結果。舊版契約檔案保持原樣，已保存的 v1、v2 結果與報告仍依原契約驗證與呈現：

```sh
# 1. 在 repo 根目錄的 hufu.yaml（不納入 git）設定（僅支援 Linux）：
#    workspace-versioning:
#      mode: required
WORKSPACE="$(hufu workspace path --team taiex-forecast)"

# 2. 原本不是 required 模式（預設 off 或 observe）的 workspace，
#    先記錄目前檔案的快照；已在 required 模式執行者可略過
hufu workspace version snapshot --workspace "$WORKSPACE"

# 3. 從目前分支建立等待新請求的分支，不會改動檔案
hufu session fork --name contracts-forecast-v3 --new-task --workspace "$WORKSPACE"

# 4. 照常查詢舊版預測，並以 --inherit-result 帶入
hufu results list --team taiex-forecast --agent forecaster --status done --limit 8
hufu run --team taiex-forecast --route team \
  --inherit-result "reflection=$RESULT_ID" -- \
  "以 $(TZ=Asia/Taipei date '+%Y-%m-%dT%H:%M:%S%:z') 為資料截止時間，先復盤，再預測下一個交易日。"
```

每次契約升級只需執行一次，之後的每日排程沿用新分支。舊版的事件、結果與報告保持原樣；新分支不會重跑父分支的任務，也不會自動帶入舊對話。repo 根目錄的 `hufu.yaml` 依目前目錄合併，之後的指令與排程都要從 repo 根目錄執行；改寫 `~/.config/hufu/hufu.yaml` 則會讓所有受管專案都改用 required 模式。required 模式會記錄 mode floor，之後要改回較低模式需執行 `hufu workspace version downgrade`；同一專案同時只能執行一個 coordinator。詳見 [workspace versioning](../../../docs/architecture/workspace-versioning.md) 與 [derived fork](../../../docs/architecture/execution-runtime.md#derived-forks-for-a-new-task)。離線回歸測試 `TestHistoricalResultCrossesResultContractUpgradeThroughDerivedFork`（`cmd/hufu`）驗證 off 與 required 兩種起始模式的這條路徑。


## 離線驗證

```sh
mise exec -- go test -p 2 ./.agent-teams/taiex-forecast/tests
```
