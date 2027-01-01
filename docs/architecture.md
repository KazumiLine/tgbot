# 架構定案（grill 共識，2026-12-20）

狀態：v1 已實作並經審計缺口修復（2026-12-20）；調度框架 Phase 1–3 已實作（2027-01-01，main `5d1a5bc`，設計見 `docs/dispatcher-design.md`、審計見 `docs/dispatcher-audit.md`，缺口修復進行中）；TG 登入/錢包轉帳待真實帳號/資金實測，未部署。研究依據見 `research-architecture-draft.md`，決策紀錄見 `docs/adr/`。

## 產品形狀
- 單一操作者、固定一組後台帳密；後台只做設定，日常交互（指揮/審批/回報）全在 Telegram。
- Agent 身分是專用 Telegram 真人帳號（MTProto，gotd/td），bio 標明 AI 助理；不做 Bot API、不冒充真人。
- 多帳號架構、先做一個帳號；每帳號獨立 session/persona/模型/policy/記憶。
- 單一 Go binary：React+Vite 前端 embed、SQLite 儲存、直接操作部署主機（一般使用者權限）。

## 模組
```
cmd/server            入口：設定、主金鑰、啟動 supervisor/scheduler/http
internal/adminapi     後台 REST API（固定帳密登入、設定 CRUD、audit/用量檢視）
（帳號 supervisor 實作於 internal/telegram Manager + adminapi）
internal/telegram     MTProto bridge（gotd/td）：登入 wizard、updates、歷史/搜尋、發送管線
internal/pipeline     訊息管線：accepted-chat gate → per-chat queue → debounce →
                      選擇性回覆判斷 → agent run → GrokBot 式多泡泡發送（typing/限速）
internal/agent        Eino 隔離層：ModelFactory/AgentFactory/ToolRegistry/EventSink；
                      ChatModelAgent ReAct、上下文壓縮、預算/迴圈 guard
internal/tools        工具 gateway（扁平檔案）：權限檢查 → audit intent → 執行 → audit finish；
                      TG/host/browser/cursor/mcp/memory/schedule/wallet 工具、敏感路徑封鎖、
                      迴圈偵測、observation masking、search_tools 窄化、ask_person、message_bot
internal/core         共用型別（Bridge/ToolContext/EventSink）
internal/config       設定載入；internal/secrets 主金鑰加密
internal/memory       短期歷史、摘要、SQLite 長期記憶（待審、來源追蹤、核心/取代）、FTS5；
                      可選 retrieval 模式：SQLite 向量（float32 BLOB）＋中文 2-gram 關鍵字混合檢索
internal/scheduler    routines（行動）/proactivity（只通知）/heartbeat、work queue+lease
internal/dispatch     調度框架核心：task registry（agent_tasks/task_steps/inbox/outbox/
                      task_events）、lease/fencing、狀態機、派工守門/預路由、上下文包、
                      選擇性回報判準、heartbeat 掃描、主動巡檢 watchlist（純函數+registry）
internal/pipeline     調度接點：dispatch.go（派工/執行器/handoff）、dispatch_report.go
  （調度部分）        （合併窗回報/heartbeat loop/審批 awakeable/提案鞏固/outbox·inbox 重投）、
                      dispatch_proactive.go（watch_manage/巡檢派工/晨間 digest/taint park）
internal/wallet       TRON（TronGrid 薄封裝+本地簽名、能量租借 provider 比價）/
                      ETH（go-ethereum）；私鑰加密 at-rest，AI 不可見
internal/store        SQLite schema/migrations、schema/migrations、audit intent/finish
web/                  React+Vite+TS 後台，build 產物 go:embed
```

## 權限與審批
- 後台設定 accepted chats（群組/私訊）；範圍內可指揮完整機器（自己人群組），逐聊天室開關、audit 記觸發者。
- 只有付款要確認：確認卡發操作者本人帳號私訊，`approve <id>` 後 signer 才簽名；群組只能發起不能批准。
- bash 風險分類：毀滅性指令直接擋下回報，其餘直接執行並記錄；sudo/主機變更逐次確認（I 定案）。
- 工具執行前寫 audit intent、執行後更新結果，audit 記 initiator_kind
  （person/routine/proactive/heartbeat/handoff/memory/deployment/unknown）。
- 審批分級：approve <id> [once|chat|always]、deny；grant 落 DB、後台可檢視/撤銷。
  Auto 代答不做（定案 Manual），此為與 OpenBot 的定案差異。
- 檔案工具封鎖敏感路徑（data 目錄/主金鑰/DB/憑證/.env/私鑰類），操作者觸發亦封鎖。
- 錢包 signer 為同 binary 子程序（tgagent signer），approval token 把關；
  同 OS 使用者，屬程序邊界非權限邊界。

## 行為（OpenBot 骨架＋GrokBot 發送）
- 三層指令（全域＞帳號 persona＞聊天室規則），指令不能擴大權限。
- 全部訊息都讀、選擇性回覆（utility 模型判斷回/不回/react），連續多則短泡泡、typing 節奏。
- Routine 與 Proactivity 分家（15 分鐘下限、fatigue 自動關、錯過不重播、每帳號啟用上限 20、
  事件/webhook 觸發、goal/outcome 型、自然語言建 routine 經驗證才寫入）；
  proactive 嚴格唯讀；heartbeat 可行動（操作者自己的檢查清單）且 audit 標記。
- 記憶待審生效（操作者明說「記住 X」直接生效）、來源追蹤、自動學習提案待審；
  記憶以 context 資料層注入（非 system）。
- 記憶檢索模式（settings `memory_retrieval_mode`，預設 `legacy`）：
  `legacy` 每輪注入所有可見的已核准記憶（原行為）。`retrieval` 時穩定前綴只放
  核心記憶（`memories.pinned=1`，上限預設 20 條／1500 字；「記住 X」寫入的記憶為核心），
  依本輪訊息以 embedding（OpenAI 相容 `/embeddings`，預設 `qwen3.7-text-embedding`，
  或 Ollama `/api/embed`；未設定、失敗或逾時 3 秒時退回字元 2-gram＋英數字關鍵字）
  檢索 Top-K（預設 6，尾段最多 1200 字）相關記憶，放在所有歷史訊息之後的易變尾段，
  以保留 provider prompt cache 前綴。向量存於 `memory_vectors`，啟動後背景補齊。
  自動學習在 retrieval 模式下先找相似既有記憶，輸出 add／supersede／noop；
  取代提案一律送「記憶待審」（不套用自動核准授權），核准後舊記憶標記 `superseded`（不刪除）。
- Skills 漸進揭露（目錄+skill_read）、工具窄化（utility 挑選+search_tools/call_tool 延遲載入）。
- 無人看守 run：迴圈偵測、每日 token 預算上限（超額暫停待確認）、stop-check nudge、
  compaction thrash 保護、observation masking（長 tool result 可回讀）。
- handoff：message_bot 型別化交接、grant、深度/次數硬上限、失敗出聲。
- 三層指令長度上限與衝突裁決形式化（全域＞persona＞聊天室）。

## 模型
- BYOK 多廠商 Model Profile：OpenAI 相容、Anthropic、Gemini、Ollama（eino-ext）；
  每帳號主模型＋utility 模型；key 加密存、後台不回顯。Eino pin 版本、自有介面隔離。

## 錢包
- TRON（TRX、USDT-TRC20）與 ETH（ETH、USDT/USDC-ERC20），多錢包標籤管理；
  AI 只選錢包與建付款意圖，操作者確認後 signer 簽名廣播。
- TRON 能量租借可插拔 provider 自動比價（TronSave 首選、CatFee 備援），
  失敗降級燒 TRX 且不超批准手續費上限；廣播前查鏈上能量到帳。
- 付款意圖狀態機落 SQLite、冪等、限額與地址簿。

## 後台頁面（只做設定）
登入、帳號列表、新增帳號 wizard（TG QR/驗證碼/2FA）、模型 profiles、人格/Skills 編輯、
工具權限、accepted chats/policy、錢包管理（匯入/標籤/限額）、排程檢視、用量/日誌/audit 檢視。

## 分階段
- v1：一個帳號跑通——MTProto 登入/收發/歷史、選擇性回覆多泡泡、後台設定、
  多模型、TG 核心工具、bash/檔案、瀏覽器、Cursor 派工、MCP、排程/記憶、錢包轉帳含能量租借。
- v2：TG 長尾工具逐項對照 Teleton 清單勾銷（stories/folders/stickers/poll/quiz 等）、
  多帳號同時運行、OpenBot 長尾行為（handoff 等）。
- 排除：TON 整合、Bot API、多租戶。（原排除的 RAG 向量庫：已加入可選的長期記憶向量檢索，預設關閉。）

## Dispatcher（Phase 1+2）

背景任務調度層在 `internal/dispatch`：`agent_tasks`/`task_steps`/`inbox`/`outbox`/`task_events` 落盤、lease/fencing、冪等鍵、狀態機（queued/running/waiting_input/waiting_approval/paused/done/failed/cancelled）。前台確定性預路由處理明確 status/cancel/steer，明確背景請求走受限工具集（無 bash/browser/wallet）派工；subagent 只吃 ≤6k token 上下文包、只回 handoff 摘要（initiator=subagent，不升格 operator）、記憶回寫提案制。`cursor_task` 改背景派工，完成以 handoff 回前台。啟動恢復掃描續跑過期 lease、重放 inbox/outbox、已 checkpoint step 不重打。setting `dispatcher_enabled=0` 切回同步路徑。設計與取捨見 `docs/dispatcher-design.md`。

Phase 2：選擇性回報（必報即時/60 秒合併窗彙報/巡檢無異常與 progress 沉默/深夜延後彙報，`delivered_at` 去重）、heartbeat 30 秒純 DB 掃描（無事零模型呼叫；waiting 逾時 park、stale 主動通知每日上限 3、未投遞回報補投）、審批 awakeable（waiting 問題直送 operator 私訊、回覆/按鈕/付款核准 signal 續跑，不佔 goroutine）、記憶提案鞏固佇列（去重/衝突留 operator/subagent 提案永不 supersede operator 值）、context-select 合併判斷（同呼叫產出 dispatch_mode＋tool_categories）。

## 調度框架（Phase 1–3，2027-01-01）

前台調度 agent＋背景 subagent，設計與取捨見 `docs/dispatcher-design.md`、決策見
`docs/adr/0006-dispatcher-foreground-background.md`。要點：

- Phase 1：持久化 task registry（四表＋task_events）、lease/fencing、step checkpoint、
  任務上下文包（≤6k tokens 取代全歷史）、前台受限工具集＋確定性預路由、Cursor 背景化、
  記憶回寫提案制。`dispatcher_enabled=0` 切回同步路徑。
- Phase 2：選擇性回報（必報/60 秒合併窗/沉默/深夜延後）、heartbeat 純 DB 掃描
  （無事零模型呼叫）、審批 awakeable（waiting 任務不佔 goroutine，operator 回答 signal 續跑）、
  記憶提案鞏固佇列。投遞 at-least-once：送出成功後才標記 delivered，heartbeat 重投
  pending outbox 與未投遞 handoff/failure inbox 事件。
- Phase 3：主動推進（watchlist 巡檢＋晨間 digest，預設關、每日上限）、stale steer-first、
  taint-lite（私人資料讀取標記、對外傳送 sink 審批、scoped grant）。裝置節點 delegate 未做。
- 同 chat 前台預設 single-writer（session 上限 1，可明示放寬）；subagent 全域並發 2。
- 開關後台唯讀顯示（`GET /api/settings` 的 `dispatch_settings`）；flag 中途切換不需重啟
  （關閉時 heartbeat 降為投遞收尾，既有任務完成投遞）。
- bench：`cmd/benchadapter` 的 `BENCH_DISPATCH=1` 調度模式 drain registry 量任務完成＋
  handoff，`path_measures` 量各路徑 token 量級；CTRB 統計版未跑。
