# 003 執行

> Assignment 如何跑：並發槽、人的保留槽、ack 紀律、後續訊息歸屬。執行骨架（runner/lease/checkpoint/heartbeat）、人的保留槽、ack 上限、Subscription 與 handback 皆已實作（README 差異清單 #11–#14）。

## 1. Worker slot（已實作）

- 全域並發上限 `GlobalConcurrency=2`（`internal/dispatch/guard.go`），claim 時排隊不拒絕派工；設定覆寫硬夾制 `MaxConcurrencyCap=8`（`ClampConcurrency`），永不無上限。免費額度下 2 是成本決定，不是效能上限（000 原則 5）。
- 每 Assignment 一 lease（預設 90s，`DefaultLeaseDuration`，長工具 heartbeat 續租帶 progress）；寫入帶 lease owner fencing，過期執行者寫不進（審計 M12）。attempts 在 claim 時 +1，毒任務耗盡進 paused。
- Timeout 分層：subagent 預設 5 分鐘、cursor 35 分鐘、一般 10 分鐘、上限 60 分鐘（`internal/dispatch/types.go` 常數）；token 預算預設 60k/上限 200k、iter 預設 20/上限 100，pre-iter 檢查超標進 paused（審計 M13）。
- Step checkpoint：每 LLM/工具呼叫完成落 `task_steps`（語意名 `llm:<iter>`、`tool:<name>:<args-hash>`），resume 同一呼叫由 checkpoint 回覆不重打——省額度與防重複副作用的同一機制。Cursor 任務 checkpoint `cursor:launched` 後重啟續 poll 同一 agent，不重派。
- 崩潰恢復：啟動 Recover 掃 expired lease/queued/paused＋pending outbox；heartbeat 重投未投遞 handoff/failure 與 outbox（逾 90s grace），at-least-once（審計 M4/L3 實際路徑記錄於 `docs/dispatcher-design.md`）。
- Shell 轉背景：長工具不卡對話的現況形狀是整個任務背景化＋progress 節流（≥60s 或階段變化才發，預設沉默只寫 registry）；dsh 的「shell 5 秒轉背景、背景上限 30 分鐘」不照抄數字，tgbot 以任務 timeout＋lease 為準（008）。

## 2. 人的訊息保留槽（已實作）

原則：**新背景工作不能擋人續作**。人（operator/accepted 成員）的 direct 訊息永遠有路進前台，不排在背景任務後面。

- 已實作的部分：(a) 前台 direct 回合不佔 worker slot——slot 只管背景 Assignment claim，前台 run 是另一條路；(b) token 層保留額：每日預算 20% 只給前台（`ForegroundReserveTokens`，背景派工守門扣保留額後才准，`GuardDispatch`）；(c) 同 chat 前台 single-writer 預設上限 1（審計 M15），投遞 flush 串行化，背景結果不與人搶同一 chat 的發言權。
- slot 層保留（已實作）：`CanClaimSlot`（`internal/dispatch/authz.go`）在 claim 時判定——非人工作（heartbeat/routine/subagent 等）至多佔 cap-1 個 slot，最後一個保留給人發起（operator/person）的工作；cap=1 時有 starvation guard（無人任務排隊才准背景用槽，人一排隊即保留）。不改 lease 語意。

## 3. Ack 上限與回報紀律

- **Ack ≤100 runes**（已實作）：派工確認泡泡只講「收到、開工、做完跟你說」量級，不預告結果、不貼簡報。`TruncateAck`/`AckMaxRunes=100`（`internal/dispatch/authz.go`）單行化＋截斷，`PreRoute` 的 dispatch ack 經此產生；派工工具回傳文字另要求前台 "Ack briefly and end your turn"。
- Progress 預設沉默（只寫 registry），必報/合併/沉默/深夜延後判準在 `internal/dispatch/report.go` `DecideReport`（相關性、10 分鐘時效、深夜或不活躍 >6h 延後 OR 條件，審計 M21）；同 chat 60 秒合併窗（`MergeWindow`），孤單完成不延遲。
- Handoff 摘要 ≤2000 runes、progress note ≤200 runes（`HandoffSummaryMaxRunes`/`ProgressNoteMaxRunes`，已實作夾制）；長結果摘要先行、全文引用附上；回報引用原任務訊息（審計 M5）。
- 主動通知每日上限預設 3（統一會計桶：stale/queued/patrol/deadline/digest 合計，必報除外，審計 M6），`dispatch_proactive_daily_cap` 負值夾為 0 不作無上限（審計 M17）。

## 4. Subscription fan-out（已實作，窄版）

Ticket 建立時訂閱其 Thread（chat）的後續訊息（`dispatch_subscriptions`，`AddSubscription`/`ListSubscriptions`/`RemoveSubscription`）：派工時建立，owner＝派工 sender；sender=0（routine/巡檢）為 **context-only**（只收上下文、不給授權）。後續訊息經 `RouteFollowUp` 判定歸屬（§5），pipeline 入口 `routeFollowUpMessage`（`internal/pipeline/dispatch_authz.go`，`OnMessage` 在 ask-reply 之後、enqueue 之前）窄版投遞，避免劫持正常對話：

- owner 對 **waiting_input/waiting_approval** 任務的 addressed 回覆（私訊或 @/reply 助理）→ 作為 steer/answer 投遞並消費（「直接回覆這則訊息即可」的確定性路徑，不靠前台模型呼叫 `task_steer`）。
- context-only → 文字附進 brief `context_history`（上限 20 則、每則 500 runes，執行器以「無授權上下文」呈現），不喚醒任務、不消費訊息，前台照常處理。
- owner 對 running/queued 任務的後續訊息僅在明示 steer 意圖時自動投遞：addressed（私聊或 @/reply-to-assistant）＋前綴標記（補充：/修正：/更正：/追加：/steer:/改成…，標記後須有分隔符與內容）或回覆帶該 task id 的助理訊息；一般聊天、ambient 群聊、非 owner、context-only、handback 片語、跨 account 一律不消費（防訂閱劫持，攻擊測試覆蓋）。投遞走 SignalTask(EventSteer)＋dedupe 防重送。
- terminal/不存在任務的 subscription 不路由（handback，§6）；同 chat 多 Ticket 依 ownership 判定，不廣播。

## 5. Follow-up ownership（已實作）

一則後續訊息只歸屬**一個** Ticket 或前台新回合。程式判定 `RouteFollowUpFor`/`RouteFollowUp`（`internal/dispatch/authz.go`）：owner 相符→route（steer 權限 only，不建新 Mandate、不升 scope）；只有 context-only 訂閱→context_only（不給權限）；超範圍語句/非 owner/無訂閱/terminal→handback；空訊息→ignore。與既有路徑的判定順序：

1. 明示 task_id／reply 任務訊息／按任務按鈕 → 該 Ticket（現況 `PreRoute` 認 task id 與 status/cancel/steer 明示語，已實作）。
2. 同 chat 只有一個 running/waiting Ticket 且發話者是其發起者或 operator、內容是補充/修正 → 該 Ticket（steer）。
3. 多個候選或內容是新需求 → 前台新回合，由前台決定新派工或 steer 哪一個；不猜。
4. 權限檢查永遠在歸屬之後：operator 私訊可管全帳號、群組內只管該群、member 同 chat＋同 sender、subagent 巢狀限同 chat，未授權回 not found（現況 `ownedTask`，審計 H4 已實作）。

Steer 語意（已實作）：只 append pending、先處理後標（at-least-once，崩潰可能重播一次不遺失）、`brief_version` 遞增、terminal 任務 steer 回錯誤（審計 M10）。

## 6. Handback（已實作）

**Handback**＝後續訊息超出訂閱 Ticket 的範圍時交回前台重新路由，而不是騎舊 Mandate 硬做或默默擴權：

- 觸發（`RouteFollowUp`）：訊息明示超範圍（「交回/新任務/不相關/超出範圍」等語句）、發話者非 subscription owner（不能 steer 別人的任務）、訂閱任務已 terminal/不存在、chat 無訂閱。判定結果 `FollowUpActionHandback`，pipeline 不消費訊息，前台以正常 admission 當新請求處理（新派工＝新 Mandate）。
- 任務執行中發現超範圍的既有路徑不變：subagent question park（waiting_input）＋failure 事件帶建議（retry/resume/abandon）、cursor 權限不足直接拒絕不降級（審計 H1）。out-of-scope 一等事件仍未做（envelope v2 候選），不宣稱已實作。
