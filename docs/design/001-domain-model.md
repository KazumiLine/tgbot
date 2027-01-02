# 001 領域模型

> 借 dsh 的 Source→Trigger→Eval→Ticket＋Mandate→Assignment 骨架，對映到 tgbot 既有實體。本文件是命名權威：新程式/文件用左欄術語，右欄是現況落點；對映不到的格子明記「延後」，不假裝存在。

## 1. 主鏈對映

```
Source（事件流） → Trigger（不可變事件） → Eval（gate 准入＋研判）
  → Ticket（調度任務） ＋ Mandate（授權記錄） → Assignment（派工執行）
  → handoff（回前台） → 選擇性回報（回原 chat）
Subscription：Thread（chat）後續訊息 fan-out 給 Ticket（003 §4，延後）
```

| 術語 | tgbot 對映 | 現況落點 |
|---|---|---|
| Source | TG updates（MTProto）、排程（routine/heartbeat）、巡檢（watchlist）、webhook、後台操作 | `internal/telegram`、`internal/scheduler/scheduler.go`、`internal/dispatch/proactive.go`、`internal/adminapi` |
| Trigger | 一則 TG 訊息／一次排程到期／一次巡檢到期／一個 webhook 事件；落盤後不可變、帶 dedupe key | TG 入口落 dispatch inbox（dedupe `tg:<account>:<chat>:<msgID>`，`internal/pipeline/dispatch.go`）；routine 列與 watchlist 列本身即排程定義 |
| Thread | 一個 chat 的對話線（private/group/channel） | `chat_policies(account_id, chat_id)`＋`messages` 歷史（`internal/memory/memory.go` `Record/Recent`） |
| Eval | gate：accepted/full_access/selective 確定性判定；assessment：selective 回覆判斷＋context-select 合併判斷（dispatch_mode＋tool_categories 一次呼叫） | `internal/pipeline/pipeline.go` `OnMessage/processSession`、`internal/pipeline/context_select.go`；形式化為 admission table 見 002 |
| Ticket | 調度任務（dispatch task）：持久化工作單位 | `agent_tasks` 列（`internal/dispatch/types.go` `Task`、`store.go` `Registry.CreateTask`） |
| Mandate | Ticket 的授權記錄：誰發起、strength、依據 Policy 版本、工具範圍、預算 | **延後**（002 §5）；現況散在 `agent_tasks` 欄位（initiator/full_access/read_only/tool_allowlist/token_budget）＋`approval_grants` |
| Assignment | 一次派工執行：claim＋lease＋executor 跑一輪 | `internal/dispatch/runner.go` `Manager.claimAvailable/launch/execute`；executor 由 pipeline 注入（subagent 或 Cursor） |
| Subscription | chat 後續訊息訂閱投遞給 Ticket | **延後**（003 §4）；現況 `task_steer` 明示＋`internal/pipeline/session_router.go` steering |
| Policy | 授權規則集合：chat_policies＋settings 開關＋grant | `chat_policies` 表、`settings` 表、`approval_grants` 表；版本化延後（002 §4） |

三條主路徑實例：

- **TG 訊息→調度任務→派工**：operator 私訊「背景查 X，做完告訴我」→ Trigger 落 inbox → Eval gate explicit → 前台 `dispatch_task` 建 Ticket（`internal/tools/dispatch.go`）→ GuardDispatch 守門 → Assignment claim 執行 → handoff 回前台 → 選擇性回報原 chat。
- **排程→任務**：routine 到期（`internal/scheduler` tick）→ 現況走 scheduler 既有 run 路徑、不進 dispatch registry（審計 M14 刻意保守，已記錄）；目標形狀是 routine Trigger 經 Eval 建 Ticket，延後，理由見 008。
- **巡檢→任務**：watchlist 到期（`dispatch_proactive_enabled=1` 才開）→ heartbeat 派 read-only Ticket（initiator=heartbeat）→ 無異常沉默、有異常才浮上來（`internal/pipeline/dispatch_proactive.go`、`internal/dispatch/report.go` `DecideReport`）。

## 2. 實體表

| 實體 | 儲存 | 關鍵欄位（現況） | 狀態 |
|---|---|---|---|
| Account（Agent 帳號） | `accounts` | operator_user_id、persona、model_profile_id、daily_token_budget | enabled 旗標 |
| ChatPolicy | `chat_policies` | accepted、full_access、selective、rules、max_concurrent_sessions | 無版本欄（延後） |
| Message（Trigger 本體） | `messages`＋dispatch `inbox` | chat_id、sender、tg_msg_id、dedupe_key | turn_state（pending/processed 等） |
| Ticket | `agent_tasks` | parent_task_id、kind、initiator、brief_json、context_pack_json、tool_allowlist、depth、token/iter 預算、lease_owner/until、wake_at、deadline_at、delivered_at、idempotency_key | 見 §3 |
| Step | `task_steps` | step_name（語意名）、output 摘要/引用、token_used | UNIQUE(task_id, step_name)，完成即不可變 |
| Event | `inbox`/`outbox`/`task_events` | kind（八種協定事件）、payload envelope v2、dedupe_key | pending→processed/sent |
| Grant | `approval_grants` | kind（payment/sudo/taint…）、pattern、chat/task 綁定、expires_at | 可撤銷；taint chat 30 天/account 90 天 |
| WatchItem（巡檢定義） | `dispatch_watchlist` | prompt、interval_hours、last_run_at、last_task_id | enabled 旗標 |
| Routine（排程定義） | scheduler 表 | kind（interval/cron/run_at/event/webhook）、prompt、chat_id | enabled、next_run |
| Memory | `memories`＋`memory_vectors`＋letta blocks | scope、status（pending/approved/superseded）、superseded_by、valid_from、pinned | 版本鏈，見 004 |
| Person | people 表 | role/trust、public_notes、private_notes（taint source） | — |
| Job（觀測層） | `agent_jobs`/`agent_job_steps` | parent_job_id/task_id | 只觀測、不作真相（與 Ticket 分工） |

## 3. Ticket 狀態機

現況實作（`internal/dispatch/types.go` `transitions`/`CanTransition`，審計 L1 嚴格化：同狀態轉移恆假、done/cancelled 終局）：

```
queued → running → done
              ├→ waiting_input / waiting_approval → queued（signal 喚醒）/ paused（逾時 park）/ failed / cancelled
              ├→ paused（預算/retry 耗盡/operator）→ queued（resume）/ cancelled
              ├→ failed（permanent；transient 可 resume→queued）/ cancelled
              └→ queued（transient retry＋wake_at 退避、lease 過期 reclaim）
queued → paused / cancelled
```

- `waiting_*` 不佔 goroutine：runner 退出、狀態落盤，signal 經 inbox 喚醒重新 claim（awakeable 形狀）；無 deadline 時預設 24h `wake_at`（`DefaultWaitingDeadline`）。
- 每轉移寫 `task_events` append-only；`agent_tasks.version` 樂觀鎖；owned 寫入帶 lease owner fencing（過期執行者寫不進，審計 M12）。
- 八種協定事件：dispatch/progress/question/handoff/failure/steer/cancel/approval_request，payload envelope v2（v1 可讀，`PayloadVersion=2`）。

## 4. 唯一寫入者

| 實體 | 唯一寫入者 | 其他元件怎麼影響它 |
|---|---|---|
| Ticket/Step/Event | `internal/dispatch.Registry`（經 `Manager`） | pipeline/tools 呼叫 Registry 方法或送 inbox signal；adminapi 只讀＋cancel 走既有 `RequestCancel` 路徑 |
| ChatPolicy/settings | 後台 adminapi（operator 操作） | pipeline 只讀；模型工具不能改 policy（指令不能擴大權限） |
| Grant | 審批閘門（operator approve/deny 後落盤） | subagent 只能發 approval_request，不能自己建 grant |
| Memory approved 值 | operator 核准／鞏固佇列（`ConsolidateMemoryProposals`） | subagent 只能提案 pending（004 §4） |
| Message 歷史 | pipeline 入口（`OnMessage` 落盤） | 工具經 gateway 發送後由 pipeline 記錄 |
| WatchItem | `watch_manage` 工具（operator-only）＋後台唯讀/刪除 API | heartbeat 只讀 due 清單、寫 last_run |
| 錢包付款意圖 | wallet 模組（intent 狀態機） | AI 只建 intent；signer 只在 operator 核准後簽名（005） |

違反唯一寫入者＝審計缺陷（先例：grant 綁定曾用 ActiveChat 推斷、並行下綁錯 chat，審計 H3；已改呼叫端傳入 chat/sender/task）。
