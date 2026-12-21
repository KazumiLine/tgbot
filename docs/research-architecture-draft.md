# Telegram AI 機器人後台 — 研究與架構草案

狀態：grill 共識確認中，尚未實現。日期：2026-12-20。

## 來源專案結論

### Teleton Agent（TONresistor/teleton-agent，MIT，TypeScript）
- 單程序＝單 Telegram 帳號＝單 agent；預設 MTProto userbot（GramJS fork），次選 Bot API（Grammy，功能未做滿）。
- 值得借：Bridge 介面＋能力過濾、訊息管線（policy→per-chat queue→debounce→agent→rate limit/flood 退避）、
  工具 registry＋scope、observation masking／auto-compaction／session reset、檔案式人格（SOUL/IDENTITY/USER/MEMORY/HEARTBEAT）、
  排程＋heartbeat、WebUI 頁面清單、setup wizard、prompt envelope 防注入。
- 不搬：TON/錢包/DEX、YOLO exec、任意 plugin 熱載入、明文 session/API key、全量訊息索引、單租戶 localhost 後台。
- 風險：userbot 全權控制真人帳號、封號與 ToS 風險；session 明文＝帳號憑證。

### OpenBot（CopilotKit/openbot，MIT 本體；Intelligence 另行授權且為硬依賴，server 以 image 交付）
- 企業 AI coworkers 工作區；八原語：Conversations、Routines、Memory、Skills、Apps、Computer、Approvals、Activity。
- 值得借（行為治理）：三層指令（組織＞Bot role＞個人，指令不能擴大權限）、審批卡（唯讀免問；傳送/刪除/分享/付款永遠問；
  Allow once/本對話/永遠/Deny）、工具 gateway 先 audit 後執行＋initiator_kind、Routine（行動）與 Proactivity（只通知）分家
  ＋15 分鐘下限/fatigue/錯過不重播、記憶待審制＋「資料非指令」、Skills 漸進揭露、型別化 handoff＋深度上限、
  無人看守 run 的迴圈偵測/預算暫停/stop-check、寫入 Idempotency-Key。
- 不搬：每 Bot 一台 computer 容器、Intelligence 依賴、AG-UI 多框架 harness、Cedar、多組織 SSO/SCIM、Chief of Staff、
  Automatic Learning、K8s 多副本。無 Telegram 通道（我們自補）。

### Eino（cloudwego/eino，Apache-2.0，v0.9.24，0.x 快速演進）
- 定位：AI runtime 核心（ChatModel、ReAct ChatModelAgent、Graph/Chain、Callback、Checkpoint Interrupt/Resume 人工審批、
  多代理 AgentTool/DeepAgent、middleware）。不是多租戶後台。
- eino-ext 模型：OpenAI（相容 BaseURL）/Claude/Gemini/OpenRouter/DeepSeek/Qwen/Ark/Qianfan/Ollama；工具含 MCP 等。
- 坑：pin 版本、自有介面隔離（ModelFactory/AgentFactory/ToolRegistry/CheckpointStore/EventSink）；
  禁用 BindTools（併發 race），用 WithTools；串流 StreamReader 單次讀取需 copy+Close；
  checkpoint 需自建持久化＋冪等＋版本降級；記憶/RAG 產品層自建（eino-ext 無 pgvector retriever）。

### Go Telegram 庫
- Bot API 首選 `go-telegram/bot`（MIT、零依賴、Bot API 10.5、webhook secret/middleware）；telebot v4 次選；
  go-telegram-bot-api 停更不選。
- MTProto `gotd/td`（MIT、活躍、low-level）：僅在確定要 userbot 時隔離加入。

## 建議架構（待 grill 定案）

單一 Go binary，前端 build 後 go:embed。

```
[Embedded Web Admin (SPA)]
        |  REST + SSE/WebSocket
[Go HTTP API]  auth/RBAC、bot registry、model profiles、tool policy、audit、approvals
        |
[Bot Supervisor]  每 bot 一 runtime instance；webhook 路由 / polling lease；啟停/設定版本重載
        |
[Update Router]  去重、per-chat 序列化、指令解析、policy gate（DM/群組/allowlist/mention）、rate limit
        |
[Session & Memory]  對話歷史、摘要壓縮、長期記憶（待審）、RAG（自建）
        |
[Agent Factory]  依 bot 設定組裝 Eino ChatModelAgent（model+tools+middleware），config version 快取
        |
[Eino Runner]  AgentEvent 串流、tool 進度、interrupt 審批、預算/迴圈 guard
        |
[Tool Gateway]  grant/policy 檢查 → audit → 執行（內建工具 / MCP / Telegram 工具）
        |
[Telegram Renderer]  placeholder+edit 節流、長訊息切分、Markdown 降級、inline keyboard 審批
[Scheduler]  routines / heartbeat / proactive checks（work queue + lease）
[Storage]  待定：SQLite 單機 vs PostgreSQL（+pgvector 自建 retriever）
[Secrets]  bot token / API key / session 加密 at-rest，後台不回顯
```

模組邊界（Go packages 草案）：`cmd/server`、`internal/adminapi`、`internal/bots`（registry/supervisor）、
`internal/telegram`（Bridge interface + botapi 實作，mtproto 預留）、`internal/agent`（Eino 隔離層）、
`internal/tools`（gateway/registry）、`internal/memory`、`internal/scheduler`、`internal/store`、`web/`（前端源碼，embed dist）。

## Grill 已定（Round 1，使用者 2026-12-20 回覆 1–4）
1. 只有使用者本人使用，後台固定一組帳密（不做多租戶/註冊/RBAC）。
2. 只做真人帳號：MTProto 原生接入（gotd/td），參考 Teleton 策略，能讀 Telegram 歷史；
   同時要有 OpenBot 式本機 Linux 與瀏覽器操作能力。不做 Bot API。
3. 可接不同 API 廠商（多 Model Profile / BYOK）。
4. 工具完整對應 Teleton（Telegram 工具）與 OpenBot（computer/browser/apps 等）內有的工具。

推論（待確認）：架構改為單操作者、多個或單個 Agent 帳號待定；工具全集是目標清單，
需分階段實現並逐項對照驗收；Linux/browser 工具使審批與沙箱邊界成為核心設計。

使用者續答原 Round 1 的 5–9（2026-12-20）：
5. AI 行為治理按照 OpenBot。
6. 不用 RAG（不做 embedding 向量檢索；歷史按需讀取，記憶形式待定）。
7. 單 binary 接 SQLite；完全貼合 TG 作為唯一交互平台（後台定位待澄清：設定/登入/日誌 vs 審批與指揮都在 TG）。
8. 前端 React+Vite+TS embed：好。
9. v1 驗收範圍：好（但已被第 2/4 點改版：真人帳號＋工具全集，需重新切分階段）。

使用者續答（2026-12-20）：
10. Linux/瀏覽器直接操作本機（不做隔離 workspace 預設層；審批仍為閘門，細節待定）。
11. 審批在 TG，TG 為唯一交互界面；後台只設定 Agent 帳號（不做日常指揮/審批）。

12. 付款類另外給錢包功能，不整合 TON（錢包形式/鏈/託管方式待定，視為獨立模組、逐次審批）。

## Grill 已定（Round 2，使用者 2026-12-20）
- A：給專用帳號（非主帳號）。
- B：多帳號架構，先做一個。
- C：登入/session 由 Muse 設計；後台固定帳密給使用者，網頁只有使用者會用。
- D：無 RAG 記憶形式照建議（短期歷史＋摘要＋檔案式長期記憶待審＋TG 歷史按需搜尋）。
- E：所有訊息都要看、選擇性回覆、越像真人越好（自然對話節奏；身分揭露界線見下）。
- I：本機權限照建議（一般使用者跑、sudo/主機變更逐次 TG 審批）。

界線：專用帳號 bio 標明 AI 助理、被問身分不否認是 AI；「像真人」指自然語氣、選擇性回覆、
打字/節奏與上下文判斷，不做隱匿冒充真人。

## Grill 已定（Round 3，使用者 2026-12-20）
- J：人格/指令層照建議。M：模型廠商照建議。N：Chromium+chromedp 照建議。
  O：後台只做設定照建議。Q：實作形式照建議。
- K：回覆風格像 GrokBot——可連續發送多則訊息、選擇性回覆（非單則長回覆/串流 edit）。
- L：基本上只有付款要確認，其他不用審批；主要指揮 Cursor agent 寫程式，不太會直接下寫入指令，
  頂多加 bash 指令判斷（風險分類）。
- P：錢包一起實作：TRON/ETH 選錢包、只做轉帳；TRON 能量租借寫進轉帳流程；
  AI 只負責選錢包與付款（操作者確認後執行）。

## Grill 已定（Round 4，使用者 2026-12-20）
- R：後台選擇要接受的聊天室（群組或私訊）——per-chat allowlist 設定。
- S：bash 風險分類照建議（毀滅性指令擋下、其餘直接跑並記錄）。
- T：GrokBot 式發送照建議。V：錢包資產照建議。W：私鑰/確認卡照建議。
- U：已開好 Cursor agent，用 API key 與其對話（官方 API 形態研究中）。

修正：操作者有本人帳號、Agent 是專用帳號，指揮/審批通道是操作者本人帳號與 Agent 帳號的私訊
（operator user ID allowlist），不是 Saved Messages。

- R 細節：後台設定範圍內的聊天室可指揮完整機器（群組只有自己人）；付款確認仍只認操作者本人私訊。
- X：能量租借策略照建議（可插拔 Provider 比價、TronSave 首選/CatFee 備援、失敗降級燒 TRX）。

## Grill 待定（frontier）
U 細節：Cursor Cloud Agents API vs 本機 CLI（研究中）。其餘已定，待寫 ADR 與架構定案。
