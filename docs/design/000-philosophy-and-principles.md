# 000 哲學與原則

> 定位一句話：tgbot 是單一操作者擁有的 Telegram 真人帳號助理——TG 是唯一交互面，後台只做設定，agent 在操作者自己的機器上以其授權做事。定案依據 `docs/architecture.md` 與 ADR-0001（MTProto 專用帳號）、ADR-0002（單 binary＋TG 唯一交互）、ADR-0004（只有付款要確認）、ADR-0006（前台調度＋背景 subagent）。

## 為什麼借 dsh 的文件形狀、不借它的世界

dsh-superagent 是「一個 GitHub repo 的主動 coding agent」研究原型；它的領域模型與授權設計完整度高於 tgbot，功能寬度（TG、記憶、錢包、Cursor）則是 tgbot 勝。借的是**設計紀律**：領域模型先行、授權語意窮舉、術語一致、編號文件、rejected concepts 逐項交代。不借的是它的假設：單 repo、GitHub/飛書 Source、worker 無審批 shell、跨 Source 身分靠 prompt。逐項取捨見 [008](008-rejected-concepts.md)。

## 原則（違反時要在文件明記例外）

1. **前台永遠保持控制權（agents-as-tools，不用 handoff 交棒）。** 使用者面對單一助理人格；subagent 不直接對使用者發訊息，結果以 handoff 事件回前台，由前台決定怎麼說（`internal/pipeline/dispatch.go` 投遞、initiator=subagent 永不升格 operator）。理由：人格一致、回報可選擇性、授權不因派工而擴散。
2. **授權先於執行，且授權是資料不是 prompt。** 誰能讓 agent 做事由確定性 gate 判定（accepted chats、full_access、grant），模型研判只能在 gate 通過後決定「要不要做、怎麼做」，不能把 ignore 升級成 explicit。形式化見 [002](002-authorization.md) admission table。現況落點：`internal/pipeline/pipeline.go` `OnMessage` gate 在任何模型呼叫之前。
3. **落盤才算發生。** 任務、事件、審批、記憶提案先寫 SQLite 再執行/投遞；投遞 at-least-once＋冪等去重，寧可重複一則不遺失（審計 M4 修復後語意，`internal/dispatch/store.go`、`internal/pipeline/dispatch_report.go`）。記憶體狀態（queue、steering）只作加速，不作真相。
4. **唯一寫入者。** 每類實體只有一個元件能寫（001 §4 表）；其他元件送事件/訊號。這是崩潰恢復與 fencing 能成立的前提（lease owner 比對、樂觀鎖 version）。
5. **成本是設計的一等公民。** 模型走 free-relay 免費額度（xKiro 約 500K token/天量級）：預設低並發（全域 2）、上下文包取代全歷史（≤6k）、heartbeat 無事零模型呼叫、判斷合併成一次呼叫、全樹共享預算＋前台保留額。任何新機制先回答「每回合多花多少 token」。
6. **記憶不開後門。** 現行規則注入＋版本鏈＋失效剔除是已量化強項（CTRB override 0/13）；subagent 回寫走提案制、永不 supersede operator 核准值。為了像別的框架而弱化記憶紀律是拒絕項（008）。
7. **安全邊界誠實標示。** 是邊界的（付款私訊確認、signer 程序邊界、敏感路徑封鎖、taint sink）寫清擋什麼；不是邊界的（full-access bash＝主機權限、per-ticket 目錄、blocked commands）明說不是，不用預設值假裝安全。見 [005](005-security-boundaries.md)。
8. **主動性分級開啟。** 會主動吵人的機制（巡檢、digest、提案自動核准、report judge）預設關，operator 明示才開；安全機制（taint-lite）預設開。目標形狀是 observe→auto（002 §7），現況是 off/on，差異已登記在 README 差異清單 #9。
9. **身分不冒充。** Agent 帳號 bio 標明 AI、被問不否認；「像真人」只做自然語氣、選擇性回覆、多泡泡節奏，不做隱匿身分。這條不重新談判（ADR-0001）。
10. **文件與實作同版。** 宣稱完成前逐條對設計文件審計（2027-01-01 調度審計教訓：83 條只 14 條完全符合，修完才歸零）。新設計進編號文件、術語進 `GLOSSARY.md`、取捨進 008，docs 結構測試（`docs_test.go（根目錄）`）守底線。

## 非目標

多租戶、Bot API、TON、通用 agent 框架、deterministic replay 引擎、完整 taint 追蹤引擎。理由逐項在 008；其中多租戶/Bot API/TON 是產品定案排除（`docs/architecture.md` 分階段節），不是技術做不到。
