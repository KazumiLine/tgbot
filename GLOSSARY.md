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
