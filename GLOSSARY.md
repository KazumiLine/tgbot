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
