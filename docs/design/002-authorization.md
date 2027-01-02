# 002 授權

> 全系統最弱、也是借 dsh 最多的一塊：誰能讓 agent 做事、授權如何隨時間存續。現況 gate 已實作且經審計 H1–H4 修復；admission table、Policy 版本、Mandate、revalidation、observe 已實作於 `internal/dispatch/authz.go` 並接線 pipeline（README 差異清單 #4–#9）。

## 1. 名詞與判定順序

- **Admission（准入）**：Eval gate 對一個 Trigger 的確定性判定，輸出 **Strength**：`explicit`（明示授權，可建 Ticket/直接執行）、`inferred`（推定授權，只可低權限動作）、`ignore`（不處理、不回覆、不建 Ticket）。
- 判定順序固定：**名單 → addressing → actor 上限**。先查 chat 是否在 accepted 名單（或 actor 是否有系統身分），再看是否 addressing agent，最後套 actor 的 strength 上限（bot 與系統觸發永遠封頂 inferred 以下，見表）。模型 assessment（selective 判斷）只能在 explicit/inferred 內決定回不回、派不派，不能把 ignore 升級。
- **Addressing** 三值：`direct`＝私訊 agent 帳號、群組 @agent、reply agent 訊息、按 agent 的按鈕；`ambient`＝accepted 群組裡沒 @ 的一般訊息；`n/a`＝系統觸發（排程/巡檢/webhook）無 addressing 概念。
- **名單**：chat 在 `chat_policies` 且 accepted=1，或 actor 是系統定義（operator 本人、已啟用 routine/watchlist、已驗證 webhook）。不在名單＝ignore，無例外通道；operator 私訊永遠在名單（operator_user_id 本人）。

## 2. Admission table（窮舉）

Actor 七類 × addressing × 名單。`—`＝該組合不可能發生（定義上不存在），判定仍給出以便組合測試窮舉。

| Actor | 名單 | direct | ambient | n/a |
|---|---|---|---|---|
| operator（本人帳號） | 在（私訊恆在；群組需該群 accepted，否則整群 ignore） | explicit | inferred¹ | — |
| accepted chat 成員（非 operator、非 bot 的真人） | 在 | explicit² | inferred | — |
| accepted chat 成員 | 不在（chat 未 accepted） | ignore | ignore | — |
| 群組他人（未 accepted 群組的任何人，含 operator 在該群的發話） | 不在 | ignore | ignore | — |
| bot（其他 bot 帳號，含 inline bot 結果） | 在（所在 chat accepted） | inferred³ | ignore | — |
| bot | 不在 | ignore | ignore | — |
| 排程（routine 到期） | 在（routine 已啟用、operator 建立） | — | — | inferred⁴ |
| 排程 | 不在（routine 已停用/刪除） | — | — | ignore |
| 巡檢（watchlist 到期） | 在（watchlist 啟用且 `dispatch_proactive_enabled=1`） | — | — | inferred⁴ |
| 巡檢 | 不在（未啟用或 proactive 關） | — | — | ignore |
| webhook（外部事件觸發 routine） | 在（routine 已啟用且驗證通過） | — | — | inferred⁴ |
| webhook | 不在（未驗證/無對應 routine） | — | — | ignore |

註：

1. operator 在群組 ambient 發話：推定可能在對成員說話（現況 instruction 明示「operator 對成員說話不是對助理說話」），只進歷史/selective 判斷，不直接建 Ticket；被 @ 或 reply 才 explicit。full_access 只認 turn target 身分（審計 H4），ambient 批次裡有 operator 訊息不整批升格。
2. accepted 成員 explicit 的權限上限由該 chat 的 full_access 決定：full_access=0 的 chat 只能發起一般工作，host/wallet/browser 類工具與 cursor 派工拒絕（審計 H1：cursor 要求 parent full-access 且非 read-only，拒絕不降級）；群組只能發起、不能批准付款/sudo/taint（批准只認 operator 私訊）。
3. bot 永遠封頂 inferred：bot 的 @ 或指令最多觸發唯讀/低風險回應，永不建 full-access Ticket、永不成為 grant 依據。理由：bot 可被第三方操控，防 prompt injection 經 bot 轉手。已實作：`SourceBot` 分類（people 表 username 以 `bot` 結尾，Telegram 保留後綴；偵測只窄化不放寬）＋`EvaluateAdmission` 封頂 inferred。
4. 系統觸發封頂 inferred：排程/巡檢/webhook 是 operator 過去的授權延續，不是當下明示。inferred Ticket 預設 read-only 或受限 allowlist（巡檢現況即 read-only＋20k 預算）；要做寫入/付款，必須在執行中升級審批（waiting_approval 等 operator 私訊），不能靠建立時的 inferred 一路做完。

Strength 的權限含義（已寫入 Mandate，`AuthorizeScope` 判定）：

| Strength | 可建 Ticket | 工具上限 | 可批准 | 記憶回寫 |
|---|---|---|---|---|
| explicit | 是 | 依 chat full_access 與 allowlist | 只有 operator 私訊 | 提案制（operator 明說「記住」直接生效） |
| inferred | 是（受限） | read-only/預設最小集；寫入需審批升級 | 否 | 只提案、不自動核准 |
| ignore | 否 | — | — | 不寫（訊息不落長期記憶） |

現況對映（已實作）：`EvaluateAdmission`（`internal/dispatch/authz.go`）是唯一判定函數，pipeline `admissionForDispatch`（`internal/pipeline/dispatch_authz.go`）以既有事實分類——operator 私訊 `SourceOperatorDM`、accepted chat 成員/群組 operator `SourceAcceptedChat`、非 accepted 群組他人 `SourceGroupOther`、bot `SourceBot`、routine 觸發 `SourceSchedule`、巡檢 `SourcePatrol`、巢狀派工 `SourceSubagent`——allowlist 取 chat policy accepted（tgbot 名單是 chat 層級，無 per-sender 名單）、addressing 取私訊/@/按鈕/reply 助理訊息、fullAccess 取 chat policy（或 operator 私訊）。`GuardDispatch` 帶 `Admission` 執行 ignore 拒絕與 inferred 上限；inferred 派工不繼承 full_access（窄化 standard），cursor 拒絕。routine 本體已走 acceptance gate（`gateRoutineRun` 接 `RunRoutine`，timer/event/webhook/manual 全涵蓋，webhook 為 verified inferred）；observe/off 記 decision 不執行、不停用 routine，one-shot 觸發被消耗不重排。

## 3. Policy 與版本（已實作）

- **Policy**＝acceptance 政策版本列（`dispatch_policies`，`CurrentPolicy`/`SetPolicy`，`internal/dispatch/authz.go`）：單調遞增版本號＋`accept_mode`（off/observe/auto，§6）。無列時預設 auto（proactive 本已 opt-in 預設關，不雙重 gate）。`chat_policies`/settings 開關本身仍無版本號；Policy 版本只管 acceptance 模式，不宣稱涵蓋全部授權規則。
- Ticket 建立時 Mandate 記錄依據的 Policy 版本（§4）。
- Policy 變更**不立即撤銷**進行中 Ticket（避免長任務因改設定被腰斬）；在下一個 resume/revalidation 點生效（§5）：accept_mode=off 擋 mandated resume，observe 不擋已授權工作的 resume（只 gate 新 acceptance）。例外不變：operator 明示取消、grant 撤銷、chat 移出 accepted 名單立即生效（後者在 resume revalidation 以 ignore 擋下；進行中任務靠 cancel）。

## 4. Mandate 不可變（已實作）

- **Mandate**＝Ticket 建立當下凍結的授權記錄（`dispatch_mandates`，`CreateMandate`/`GetMandate`）：task、Policy 版本、strength、source、scope（read_only/standard/full_access/cursor；payment 永不 mandate 授權，走既有 operator 私訊確認）。DB trigger 禁 update/delete；第二次寫入拒絕（`ErrMandateExists`），授權歷史不改寫。steer 改需求只 append 事件＋`brief_version` 遞增，不改 Mandate；擴權需新派工（新 Mandate），subagent 不能自行擴張（巢狀派工封頂 inferred/standard）。
- 接線：`dispatchTaskTool`（含 cursor/run_subagent）與巡檢派工在 CreateTask 成功後、claim 前寫 Mandate＋Subscription（003 §4）；寫入失敗取消任務回滾並回報錯誤，不留無 mandate 的可執行任務。冪等重試（created=false）保留原 Mandate 狀態；authz 前的舊任務無 Mandate，resume 時收斂（§5）：standard/read_only 補建 inferred mandate，full_access/cursor 不補建。
- 預算/allowlist/deadline 等執行參數仍在 `agent_tasks` 欄位與 brief，不進 Mandate 本體；`task_resume` 追加預算在 revalidation 通過後才寫入，擋下時不留副作用。

## 5. Resume revalidation（已實作）

Ticket resume 前重新驗證 Mandate 對**現行**授權是否仍成立（`RevalidateMandate`，`ResumeWithAdmission`；`task_resume` 以呼叫端現行 admission 全驗，`force=true` 只覆寫 error class、永不覆寫授權）：

1. Policy accept_mode=off → 擋下（`ErrResumeBlocked`）。
2. 現行 admission=ignore（chat 移出 accepted、bot 不在名單等撤權）→ 擋下。
3. 現行 strength 低於 Mandate strength（降級，如 explicit 任務被 ambient/inferred 呼叫端 resume）→ 擋下；operator 私訊 resume 恆 explicit，可接手。
4. Mandate scope 需 explicit＋full_access 而現行站位不提供 → 擋下（不默默降級續跑、不默默用舊權限跑完）。
5. 無 Mandate 的舊任務（已收斂）：standard/read_only 首次 resume（或 Recover sweep，僅 paused/waiting/failed）補建保守 inferred mandate，補建後撤權與 policy off 完全生效；full_access/cursor legacy 永不補建（防洗白），僅 operator 私聊 explicit＋full_access standing 可 resume 且每次都要明示，policy off 連 operator 也擋。已 queued 的 legacy 被 claim 不經 resume、policy off 不擋 claim（與 mandated 任務相同語意：policy 在 acceptance/resume 點生效）。

lease 過期 reclaim 續跑仍只驗 lease fencing（進行中 attempt 的續作，不是新授權）；revalidation 點是 resume。

## 6. Observe→auto（已實作）

主動/inferred 工作的 acceptance 三檔（Policy accept_mode，`GateAcceptance` 記 `dispatch_decisions`，含 would_accept 與理由、dedupe 防 heartbeat 洗版）：

- **off**：不接受新 inferred 工作（decision would_accept=false）；mandated resume 亦擋（§5）。
- **observe**：照常 Eval 並記錄 would-accept Decision，不建可執行 Ticket、不派工；operator 看紀錄確認判準後切 auto。observe 不擋已授權任務 resume。
- **auto**：真的執行（預設值；proactive 巡檢另有 `dispatch_proactive_enabled` opt-in 預設關，不雙重 gate）。

operator 入口：後台調度總覽 Policy 區塊（`GET/POST /api/dispatch/policy`，admin auth＋audit `dispatch_policy_set`，版本歷史可查，同 mode 重切仍建新版本）。接線點：巡檢在 `ReservePatrol` 走 gate、routine 本體在 `gateRoutineRun` 走 gate（observe 不耗 slot/cap，切 auto 同 slot 可跑）；inferred 派工（routine/ambient/bot/巢狀 subagent）在 `dispatchTaskTool` 走 gate。explicit 人類派工永不走 gate——直接明示不是 auto-acceptance，observe/off 不得吃掉它。新增主動機制仍不得直接上 auto 預設；安全機制（taint-lite）相反：預設開、關閉需明示（007）。

## 7. 審批與 grant（已實作，邊界見 005）

- 審批四態語意：allow（grant 命中自動核准）／ask（operator 私訊確認卡）／handoff（park 等 signal）／deny（毀滅性指令直接擋）。落點 `internal/tools/gateway.go`（policy→audit intent→執行→audit finish）、`internal/pipeline` 審批 awakeable。
- Grant 分級 approve once/chat/always，綁呼叫端 chat/sender/task（審計 H3），taint grant 有期限（chat 30 天/account 90 天，審計 M18），後台可查可撤。付款 grant 自動核准是 operator 明示授權的延續，例外明記於 005 與審計 L4，不寫成「付款永遠確認」。
