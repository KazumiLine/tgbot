# 006 後台 attention panel 與 stage

> 後台只做設定（ADR-0002），日常交互在 TG。本文件定 attention 視圖：後台打開先看到「需要人的事」，不是全量任務表。attention 佇列與 stage 欄已實作（`internal/dispatch/attention.go` `StageOf`/`AssessAttention`，adminapi overview 暴露；README 差異清單 #21）。

## 1. 現況落點（已實作）

- API：`internal/adminapi/dispatch.go`——`GET /api/dispatch/overview`（任務/ledger/主動會計唯讀彙總，含 `attention` 佇列、`attention_count`、`stage_counts`，每任務帶 `stage`/`attention`）、`GET /api/dispatch/tasks/{id}`（詳情含 goal/criteria/result，不含 brief/context-pack 本體）、`POST /api/dispatch/tasks/{id}/cancel`（走 registry 既有 RequestCancel）、`GET/DELETE /api/dispatch/watchlist[/{id}]`。steer/answer 不暴露於後台（需 pipeline Manager 喚醒 runner），留在 TG `task_*` 工具。
- UI：`web/src/pages/Dispatch.tsx`（調度總覽頁，本地 commit、截圖待 operator 確認後推版——既有待辦，不在本文件範圍）。
- 開關唯讀顯示：`GET /api/settings` 的 `dispatch_settings`（raw/effective/default，審計 M17），改值仍是 settings 表編輯（007）。

## 2. Attention panel（已實作）

**Attention**＝需要 operator 做決定或知情的事項佇列，由確定性規則從 registry 衍生、零模型呼叫（`AssessAttention`/`SortAttention`，`internal/dispatch/attention.go`）。排序 rank：0 等批准＞1 等回答＞2 失敗待處置＞3 預算暫停＞4 卡住/逾期（lease 過期、stale、queued 卡住、deadline）＞5 暫停待處置/完成未投遞。

| Attention 類別（reason_code） | 來源條件 | operator 動作（TG 為主、後台為輔） |
|---|---|---|
| waiting_approval | Ticket status=waiting_approval（付款/taint/工具審批） | 私訊 approve/deny（後台只顯示、不代批） |
| waiting_input | status=waiting_input（task_question） | 私訊回答/按鈕（owner 回覆經 follow-up 路由投遞，003 §4） |
| failure_needs_human | status=failed 且尚未投遞知情 | task_resume（force）/取消/忽略 |
| paused_budget | status=paused 且預算/iter 超標（`BudgetPaused`） | 追加預算 resume/取消 |
| lease_expired/stale_running/queued_stuck/deadline_* | progress/lease/排隊/deadline 超窗 | 查看/steer/取消 |
| paused_needs_decision/undelivered_result | 非預算 paused、done 未投遞 | 知情/處置 |

非任務三類已進 overview `policy_attention`：observe would-accept 待確認（計數＋最近 10 件）、目前 Policy 版本/mode、記憶提案待審計數，後台「需要你處理」區塊顯示計數。後台首頁徽章與「無待處理」空狀態屬 UI 呈現，API 已給 `attention_count`。已投遞且無需動作的完成任務不進 attention（那是 digest 的事，003 §3）。

## 3. Stage 表（已實作）

**Stage**＝Ticket 目前「在等誰/在做什麼」的階段，由 status（＋paused 是否預算）確定性衍生，不新增狀態機狀態（狀態機權威在 001 §3）。實作六值（`StageOf`，`internal/dispatch/attention.go`；未知 status→`unknown` fail-closed 顯示）：

| Status | Stage | 等待對象 |
|---|---|---|
| waiting_approval | waiting_approval | operator 私訊（付款/taint/工具審批） |
| waiting_input | waiting_input | operator/發話者 |
| paused（預算/iter 超標） | waiting_budget | operator（追加/取消） |
| paused（其他） | waiting_input | operator |
| running | running | subagent/Cursor |
| queued | queued | worker slot/時鐘 |
| done/failed/cancelled | finished | —（細分靠 status 本身與 attention reason） |

stage 在 API 層衍生（`dispatchTaskView.stage`，overview 另以 SQL 同口徑算 `stage_counts`），不落 DB、不改狀態機；純函數＋表驅動測試（`internal/dispatch/attention_test.go`）。更細的等待原因（stale/逾期/未投遞等）由 attention `reason_code` 表達，不再細分 stage。
