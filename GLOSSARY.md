# Telegram Agent 平台

單一操作者透過網頁後台管理由 AI 操作的 Telegram 真人帳號，帳號能使用 Telegram、本機與瀏覽器工具完成任務。

## Language

**操作者**:
唯一使用後台的人，擁有所有 **Agent 帳號** 與工具權限的最終決定權。
_Avoid_: 管理員、租戶、用戶

**Agent 帳號**:
由 AI 透過 MTProto 操作的 Telegram 真人帳號，是訊息的發送與接收身分。
_Avoid_: 機器人、bot、userbot（指實作方式時除外）

**工具**:
Agent 可呼叫的一項具體能力，例如傳送 Telegram 訊息、執行 Linux 指令或操作瀏覽器。
_Avoid_: 功能、插件（插件指可安裝的擴充包）

**審批**:
**操作者** 在一項 **工具** 執行前，批准或拒絕該次執行的決定。
_Avoid_: 確認、授權（授權指長期權限設定）

**前台調度 agent**:
面對使用者的單一助理人格：判斷直接回答或派工、收背景結果決定怎麼回報，永遠保持控制權。
_Avoid_: 主 agent、supervisor（指實作角色時除外）

**背景任務（dispatch task）**:
落盤於 task registry 的持久化工作單位，有狀態機、lease、checkpoint 與投遞標記；
由 subagent 或 Cursor 在背景執行，結果以 handoff 回前台。
_Avoid_: job（指 agent_jobs 觀測層）、routine（指排程觸發）

**任務上下文包**:
派工時程式組裝的自包含輸入（簡報、規則切片、相關記憶、歷史窗、權限、回報契約），
subagent 不吃全歷史。總量目標 ≤6k tokens。
_Avoid_: prompt、context（泛稱時除外）

**handoff**:
背景任務完成/失敗/提問時回前台的事件與合成訊息；前台只看摘要，不看 subagent 全過程，
且永不升格 operator 身分。
_Avoid_: 回呼、callback

**heartbeat**:
定時純 DB 掃描（wake_at、stale、未投遞回報、outbox/inbox 重投）；無事零模型呼叫、零發送。
_Avoid_: 輪詢模型、定時喚醒 agent

**選擇性回報**:
結果浮上來的確定性判準：必報、合併窗、沉默、深夜延後；模糊類才花一次 utility 判斷。
_Avoid_: 通知策略（泛稱時除外）

**Source（來源）**:
事件流的入口：TG updates、排程、巡檢、webhook、後台操作。定義見 `docs/design/001-domain-model.md`。
_Avoid_: 通道、平台（泛稱時除外）

**Trigger（觸發）**:
Source 產生的一次不可變事件（一則訊息、一次排程到期），落盤帶 dedupe key，是 Eval 的輸入。
_Avoid_: 事件（指協定事件 inbox/outbox 時）、訊息（泛稱時除外）

**Eval（准入研判）**:
對 Trigger 的兩段判定：gate 確定性准入（Admission）＋assessment 模型研判（回不回、派不派）。
_Avoid_: 判斷、路由（泛稱時除外）

**Ticket（調度任務）**:
Eval 通過後建立的持久化工作單位，即背景任務（dispatch task）落 `agent_tasks` 的列；兩詞同義，設計文件用 Ticket、程式用 task。
_Avoid_: 工單、issue、job（指觀測層）

**Mandate（授權記錄）**:
Ticket 建立當下凍結的授權依據：發起者、Strength、Policy 版本、工具範圍、預算；建立後不可變，擴權需 operator 明示產生新版本。
_Avoid_: 授權（泛稱長期權限設定時）、brief（指任務簡報）

**Assignment（派工執行）**:
Ticket 的一次執行嘗試：claim＋lease＋executor 跑一輪；同一 Ticket 可有多個 Assignment（retry/resume/reclaim）。
_Avoid_: 派工（指 dispatch 動作時）、run（指 agent loop 時）

**Subscription（訂閱）**:
Ticket 訂閱其 chat 後續訊息的投遞關係，分 context-only（只收上下文、不給授權）與 follow-up（可 steer）。
_Avoid_: 追蹤、watch（指巡檢 watchlist 時）

**Policy（授權政策）**:
某帳號某時刻的授權規則集合：chat_policies＋settings 開關＋有效 grants；目標版本化，變更不立即撤銷進行中 Ticket。
_Avoid_: 設定（泛稱時）、規則（指記憶現行規則時）

**Admission（准入）**:
Eval gate 對 Trigger 的確定性判定，依名單→addressing→actor 上限順序輸出 Strength。
_Avoid_: 過濾、gate（指實作位置時除外）

**Strength（授權強度）**:
Admission 的輸出三值：explicit（明示，可建 Ticket）、inferred（推定，受限動作）、ignore（不處理）。
_Avoid_: 權限等級、優先級（指排程優先序時）

**Observe（觀察模式）**:
主動工作的中間檔：照常研判與記錄 would-accept Decision，但不真的派工/發送；確認後才切 auto。
_Avoid_: 預覽、dry-run（指一般試跑時）

**Attention（待處理）**:
需要操作者做決定或知情的事項佇列（等批准、等回答、失敗待處置等），由 registry 確定性衍生。
_Avoid_: 通知、提醒（泛稱時）

**Stage（階段）**:
Ticket「在等誰/在做什麼」的人話階段，由 status＋等待原因衍生，不新增狀態機狀態。
_Avoid_: 狀態（指 status 狀態機時）、進度（指 progress note 時）

**Handback（交回）**:
Ticket 發現工作超出 Mandate 範圍時停止擴張、把現況交回前台重新路由的語意。
_Avoid_: handoff（指完成/失敗/提問回前台的事件）、退回
