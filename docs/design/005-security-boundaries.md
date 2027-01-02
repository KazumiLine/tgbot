# 005 安全邊界

> 誠實標示哪裡是邊界、哪裡不是（000 原則 7）。tgbot 不借 dsh 的「worker 無審批 shell 當預設」；授權層（002）與執行層閘門同時存在。

## 1. 邊界地圖

| 機制 | 是邊界嗎 | 擋什麼 | 落點 |
|---|---|---|---|
| accepted chats gate | 是 | 未授權 chat 的一切觸發 | `internal/pipeline/pipeline.go` `OnMessage` |
| full_access 只認 turn target | 是 | 群組批次升格、member 借 operator 在場取得主機權限 | `processSession`（審計 H4） |
| 工具 allowlist 預設最小集 | 是 | subagent 空清單＝全工具（已修）；背景直發 tg_send_* gateway 擋 | `internal/tools/subagent.go` `DefaultSubagentAllowlist/MergeSubagentAllowlist`、`gateway.go`（審計 H2） |
| cursor 派工要求 parent full-access | 是 | 非 full-access chat 經 Cursor 取得 full-access 執行 | `GuardDispatch`＋pipeline（審計 H1） |
| 付款 intent＋operator 私訊確認 | 是 | AI 自行付款；群組批准 | ADR-0004、wallet intent 狀態機 |
| signer 子程序＋approval token | 程序邊界 | AI 程序直接讀私鑰簽名 | ADR-0005；同 OS 使用者，**非權限邊界**，明說 |
| 敏感路徑封鎖 | 是 | 檔案工具讀 data 目錄/主金鑰/DB/憑證/.env/私鑰類（operator 觸發亦封） | `internal/tools/sensitive.go`、`fileread.go` |
| bash 風險分類 | 部分 | 毀滅性指令直接擋；sudo/主機變更逐次確認；其餘直接執行＋audit | `ClassifyBash`（`internal/tools/gateway.go`） |
| taint-lite＋scoped grant | 部分 | 私人資料讀取後對外傳送未審批 | `internal/tools/taint.go`（§3） |
| audit-first | 追溯邊界 | 無痕執行；initiator/task_id 可追整棵任務樹 | gateway policy→audit intent→執行→audit finish（審計 M19） |
| per-ticket 目錄/blocked commands | **不是** | 只建立預設，絕對路徑可繞；不宣稱隔離 | 與 dsh 同樣誠實標示 |
| full-access bash 本身 | **不是** | full-access chat 的 bash＝部署主機一般使用者權限 | 授權決定在 002，不在執行層假裝 |

## 2. 付款（已實作）

- 本機熱錢包：AI 只選錢包＋建 payment intent；確認卡發 operator 本人私訊，`approve <id>` 後 signer 才簽名廣播（TRON/ETH，`internal/wallet`）。群組只能發起不能批准；subagent 付款 park `waiting_approval`，不能自己批准。
- 明記例外（審計 L4）：(a) operator 先前以 approve chat/always 建立的 grant 命中時，付款/sudo 可自動核准（audit 留痕、後台可撤）——這是 operator 明示授權延續；(b) WalletConnect 付款請求無確認卡，因不動用伺服器私鑰、operator 在自己手機錢包簽署即確認。文件與回報不得寫「付款永遠私訊確認」而不提例外。
- 限額、地址簿、intent 冪等與狀態機落 SQLite；私鑰加密 at-rest、AI 不可見。

## 3. Taint-lite（已實作，範圍明示）

- Source：people private_notes、vault、錢包資料讀取標記 taint（per-run＋per-(account,chat) 2 小時滑動窗）。
- Sink：`tg_send_*`/`send_buttons` 到其他 chat、`message_bot` 到其他帳號、cursor brief 外送（`dispatch_task kind=cursor`，審計 H1）。同 chat 傳送不攔（資料本就在該 chat 歷史）。
- 放行：scoped grant（`approval_grants` kind=taint，pattern 帶收件人、期限 chat 30 天/account 90 天、後台可查可撤，審計 M18）；approve once 發 30 分鐘 once-token 綁 account+chat+task+pattern；背景任務 park 等 approve/deny signal。
- **不在範圍**（明說，不假裝完整追蹤）：browser 表單送出、bash 網路呼叫（沿用毀滅性/sudo 閘門）、記憶搜尋不算 source（標了會癱瘓正常外送）。完整 taint 引擎是 rejected concept（008）。
- 開關 `taint_lite_enabled` 預設開，關閉需明示（007）。

## 4. Shell 與主機（不借無審批預設）

- 前台無 bash/browser/wallet（受限工具集 `ForegroundTools`，`internal/dispatch/guard.go`）；subagent allowlist 預設最小集排除 wallet/browser/cursor/直發，明示 allowlist 才加且受 guard。
- bash 毀滅性指令擋下回報；sudo/主機變更逐次確認（grant 例外同 §2）；工具執行 audit 記 initiator（person/routine/heartbeat/subagent…）＋task_id。
- 部署主機以一般使用者權限跑單 binary；後台固定帳密、只做設定。主金鑰加密（`internal/secrets`），key 後台不回顯。

## 5. 注入面

- 群組他人/bot 的內容是資料不是指令：admission 封頂（002）、群組任務不寫長期記憶、記憶注入是資料層、指令三層不能擴大權限。
- 外部內容（webhook、網頁、檔案）觸發的工作封頂 inferred（002 表），寫入/付款需審批升級。
- 憑證不進記憶/回報/日誌明文；記憶寫入過 secret redaction（`internal/memory/redact.go`）。
