# Telegram Agent 平台

單一操作者的 Telegram AI Agent：專用真人帳號（MTProto）接入，網頁後台只做設定，
日常指揮/審批/回報全在 Telegram。架構定案見 `docs/architecture.md`，決策見 `docs/adr/`，
完成狀態見 `docs/tickets.md`。

## 建置

需求：Go 1.27+、Node 24+（只建前端時需要）。

```bash
make build   # 建前端 -> embed -> 產出 ./tgagent 單 binary
# 或只建後端（前端用已 embed 的版本）:
go build -o tgagent ./cmd/server
```

## 啟動

```bash
./tgagent
# 後台 http://127.0.0.1:8787
```

首次啟動會在 `data/` 建立 SQLite、主金鑰 `data/master.key`（0600），
並產生固定後台帳密寫入 `data/admin-credentials.txt`（0600），登入後可在設定頁改密碼。

也可用環境變數指定：

| 變數 | 說明 | 預設 |
|---|---|---|
| `TGAGENT_ADDR` | 後台監聽位址 | `127.0.0.1:8787` |
| `TGAGENT_DATA_DIR` | 資料目錄 | `data` |
| `TGAGENT_MASTER_KEY` | 主金鑰（base64 32 bytes 或 passphrase）；未設則用 `data/master.key` | — |
| `TGAGENT_ADMIN_USER` / `TGAGENT_ADMIN_PASSWORD` | 首次啟動的後台帳密 | `admin` / 隨機產生 |
| `TGAGENT_WORKSPACE` | host 工具預設工作目錄 | `data/workspace` |
| `CURSOR_API_KEY` | Cursor agent API key（也可在後台設定頁填） | — |
| `CHROMIUM_PATH` | Chromium 路徑（瀏覽器工具） | 自動偵測 |

## 首次設定流程

1. 登入後台 → 模型 Profiles：新增主模型（OpenAI 相容/Anthropic/Gemini/Ollama）與 utility 模型。
2. TG 帳號 → 新增帳號 → 登入 wizard：填 my.telegram.org 的 `api_id/api_hash`，
   用 QR 掃碼或手機驗證碼（+2FA）登入專用帳號。
3. 編輯帳號：persona、operator_user_id（你本人帳號的 user id，指揮/審批通道）、選模型。
4. Accepted Chats：從 dialogs 加入要接受的聊天室，設定 full_access（可指揮完整機器）與 selective（選擇性回覆）。
5. 視需要：工具權限、Skills、MCP servers、錢包（匯入私鑰，加密儲存）、排程。

之後在 Telegram 私訊 Agent 帳號即可指揮；付款確認卡也會發到該私訊，回 `approve <id>` 執行。

## 調度框架（背景任務）

長任務可派給背景 subagent（`dispatch_task`），前台立刻 ack、做完以 handoff 回報；
查狀態/取消/補需求用 `task_status`/`task_cancel`/`task_steer`，或直接說「背景查…做完告訴我」。
任務落盤（registry＋checkpoint），重啟可續跑；回報走選擇性策略（必報/合併/沉默/深夜延後），
heartbeat 定時掃描未投遞結果並重投。主動巡檢（watchlist）與晨間 digest 預設關
（`dispatch_proactive_enabled=1` 開啟）。所有調度開關可在後台設定 API 唯讀檢視
（`GET /api/settings` 的 `dispatch_settings`，含現值/生效值/預設）；`dispatcher_enabled=0`
切回同步路徑，中途切換不需重啟（既有任務仍完成投遞）。設計與取捨見
`docs/dispatcher-design.md`，審計見 `docs/dispatcher-audit.md`。

## 安全模型

- 後台固定一組帳密、cookie session；預設只綁 `127.0.0.1`，對外請用反向代理+TLS 或 SSH tunnel。
- 所有秘密（TG session、api_hash、模型 key、錢包私鑰、Cursor/TronGrid key）
  以主金鑰 XChaCha20-Poly1305 加密 at-rest，後台不回顯。
- 只有付款要操作者私訊確認（approve <id> [once|chat|always] 分級授權，後台可撤銷）；
  bash 毀滅性指令直接擋下、sudo/主機變更逐次確認；工具執行前寫 audit intent。
  程序以一般使用者權限跑，不要用 root。
- 檔案工具封鎖敏感路徑（data 目錄、主金鑰、DB、憑證、.env、私鑰類），操作者觸發亦封鎖。
- 錢包簽名由同 binary 的 signer 子程序執行（approval token 把關），主程序不解密錢包私鑰；
  同 OS 使用者，屬程序邊界隔離。
- Agent 帳號請用專用帳號；登入後會自動在 bio 標明 AI 助理（帳號設定 auto_bio 可關閉）。
- 後台只做設定：記憶審核、排程建立、指揮與審批都在 Telegram；後台可檢視/撤銷授權 grants。

## 部署（systemd 範例）

```ini
[Unit]
Description=Telegram Agent Platform
After=network-online.target

[Service]
User=tgagent
WorkingDirectory=/opt/tgagent
ExecStart=/opt/tgagent/tgagent
Environment=TGAGENT_ADDR=127.0.0.1:8787
Environment=TGAGENT_DATA_DIR=/opt/tgagent/data
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

瀏覽器工具需要主機有 Chromium；Cursor 派工需要主機有 `agent`/`cursor-agent` CLI 與 API key。
兩者缺席時對應工具會明確報錯，其餘功能不受影響。

## 開發

```bash
make test   # go test ./...
make vet
cd web && npm run dev   # 前端開發（/api proxy 到後端）
```
