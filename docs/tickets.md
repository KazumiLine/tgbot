# v1 Tickets 勾銷（2026-12-20）

狀態：done / partial / blocked。誠實標示，未實機驗證者不寫 done 滿格。

## 1. 基礎
- [done] Go module、`cmd/server` 單 binary（112MB，含 embed 前端）
- [done] SQLite（modernc 純 Go）schema/migrations、WAL
- [done] Secrets 主金鑰（env 或 `data/master.key` 0600）XChaCha20-Poly1305 加密 at-rest、後台不回顯
- [done] 固定帳密登入（首次產生寫 `data/admin-credentials.txt` 0600、argon2id 雜湊、可改密碼）

## 2. 後台
- [done] REST API 全端點 + React/Vite/TS 前端 build 後 go:embed
- [done] 頁面：登入/儀表板/帳號+登入 wizard/模型 profiles/人格 Skills/工具權限/
  accepted chats/MCP/錢包/排程（唯讀）/記憶（唯讀，TG 審核）/授權 grants/用量 audit 日誌/設定；手機適配
- [done] 冒煙：啟動 binary、登入、dashboard、建 profile（key 不回顯）、工具權限 API
- [done] 截圖 `docs/screenshots/`（login/dashboard/accounts/mobile）

## 3. Telegram MTProto（gotd/td v0.180.0）
- [done] QR 與手機驗證碼+2FA 登入流程（後台 wizard 驅動）、session 加密儲存/還原
- [done] updates 接收、dialogs/歷史/搜尋/全域搜尋、發送/回覆/edit/刪除/react/typing/
  照片/文件/join/leave/kick/ban/pin/poll/profile、限速與 flood wait 退避、peer access-hash 快取
- [partial] 無真實帳號實機驗證（環境無帳號）；單元測試 13 個覆蓋 peer 轉換/限速/flood 解析/
  login 狀態機/訊息轉換，登入流程做到可實際操作，待操作者用專用帳號首登驗證

## 4. Agent（Eino v0.9.24 pin）
- [done] ChatModelAgent ReAct、介面隔離（ModelFactory/Runner/ToolRegistry 等價層）
- [done] 模型 profiles：OpenAI 相容/Anthropic/Gemini/Ollama（eino-ext）；主+utility 模型
- [done] 上下文組裝（摘要+歷史+長期記憶 context 資料層+skills 目錄漸進揭露）、MaxIterations/timeout/預算/迴圈/stop-check/thrash guard、用量記錄（含 account_id）
- [done] 假 OpenAI 相容伺服器測試驗證 tool loop 與 utility generate

## 5. 訊息管線
- [done] accepted chats gate（per-chat accepted/full_access/selective）、per-chat queue、debounce
- [done] 選擇性回覆（utility 模型 reply/ignore/react）、GrokBot 式多泡泡（拆分/typing/節奏）
- [done] 操作者私訊指揮/審批通道（approve/deny：付款/記憶/sudo）

## 6. 工具 gateway
- [done] audit intent 先行+執行後更新結果（審計修復）、initiator_kind、工具權限開關、full-access 分類閘門、敏感路徑封鎖
- [done] TG 核心工具 15 個、bash（毀滅性擋下/sudo 確認）、檔案讀寫列目錄
- [done] 瀏覽器 chromedp（navigate/read/click/type/eval/screenshot、持久 profile；
  本機無 Chromium 時明確報錯，CHROMIUM_PATH 可指 Playwright chromium）
- [done] Cursor CLI 派工（stream-json 解析、session resume、git diff 摘要、不自動 commit/push；
  本機無 cursor-agent 時明確報錯）
- [done] MCP client（stdio + streamable HTTP，工具動態註冊）
- [done] web fetch/search（可設定搜尋 URL）、記憶工具、排程工具、錢包工具

## 7. 記憶（無 RAG）
- [done] 短期歷史、摘要壓縮（utility 模型）、長期記憶待審（TG/後台核准）、FTS5 搜尋
- [done] 私聊記憶不進群組（測試覆蓋）
- [done] 可選 retrieval 模式：核心記憶留在穩定前綴、相關記憶 Top-K 注入尾段、embedding＋2-gram 混合檢索、取代提案待審、後台釘選與設定（預設 legacy）

## 8. 排程
- [done] routines/proactive/heartbeat、15 分鐘下限、fatigue 10 次自動關、錯過不重播、SQLite work queue

## 9. 錢包
- [done] TRON（TRX/USDT-TRC20，TronGrid 薄封裝+本地 secp256k1 簽名）與
  ETH（ETH/USDT/USDC-ERC20，go-ethereum）；多錢包標籤、後台匯入私鑰加密存
- [done] AI 只見標籤/地址/餘額；付款意圖狀態機+冪等、確認卡發操作者私訊、approve 後 signer 簽名廣播
- [done] 限額（單筆/每日）/地址簿；能量租借 provider 介面+TronSave/CatFee 實作、自動比價
  （現有能量/租借/全燒）、失敗降級燒 TRX 不超 fee cap、廣播前查鏈上能量到帳
- [partial] 無真實資金/testnet 實測；單元測試 12 個覆蓋地址推導/金額換算/限額/冪等/
  確認卡/簽名驗證/provider 報價解析（mock）。CatFee API 依公開文件實作，未實測到帳，
  失敗時自動降級 TronSave/燒 TRX

## 10. 文件與驗收
- [done] README（建置/啟動/設定/systemd 範例）、本 tickets、截圖
- [done] `go vet ./...` 過、`go test ./...` 全過（adminapi/agent/memory/pipeline/secrets/
  telegram/tools/wallet）、前端 `npm run build` 成功、binary 啟動冒煙通過

## 定案與現實衝突紀錄
- chromedp v0.24 改為泛型 API（Run[T]/Do/CSS()），已照新 API 實作；首次 Run 不可用 timeout context。
- Eino 依賴的 sonic 不支援 go1.27，自動 fallback encoding/json（啟動有 WARNING，無功能影響）。
- gotd/td 的 tg 套件編譯吃記憶體與 /tmp 空間：建置需 `GOFLAGS=-p=1 GOTMPDIR=<大目錄>`，
  已寫入 Makefile 註解外的人工建置注意事項（本機實測）。
- 前端送出格式與後端型別差異（mcp args 陣列、限額數字、model_profile_id=0）已在後端做相容解析。
- FTS5 預設 tokenizer 對中文分詞有限，記憶搜尋中文效果有限（TG 原生搜尋工具補足）。

## 11. 審計缺口修復（2026-12-20，高+中+低+簡化版補齊）
- [done] 高：檔案/媒體/瀏覽器/Cursor 路徑敏感封鎖（data/主金鑰/DB/憑證/.env/私鑰，symlink 解析，操作者亦封鎖）
- [done] 高：audit intent 先行、sudo/付款執行補 audit、崩潰留 intent
- [done] 中：bio 自動標明 AI（auto_bio 開關預設開；真實帳號未實測）
- [done] 中：迴圈偵測、每日 token 預算（超額暫停待確認）、stop-check nudge、compaction thrash 保護
- [done] 中：Skills 漸進揭露（目錄+skill_read）、工具窄化（utility 挑選+search_tools/call_tool、門檻可設定）
- [done] 中：signer 子程序隔離（approval token 把關、匯入亦走 signer；同使用者程序邊界）
- [done] 低：後台記憶審核/排程寫入改唯讀（405）、grants 檢視/撤銷、daily_token_budget/auto_bio 設定
- [done] 低：記憶 context 資料層注入、proactive 嚴格唯讀、heartbeat 權限寫明、ask_person 工具
- [done] 低：Eino AgentFactory/ToolRegistry/EventSink 補齊並實際使用、文件更正
- [done] 簡化補齊：三層指令上限/衝突裁決、審批分級 once/chat/always（Auto 代答不做，定案差異）、
  routine 上限 20/事件+webhook 觸發/goal 型/自然語言建 routine 驗證寫入、記憶來源追蹤/「記住 X」直生效/
  自動學習提案（記憶+skill 待審）、observation masking+tool_result_read、initiator_kind 全種類、
  handoff message_bot（grant/深度/次數上限/失敗出聲）
- [partial] stop-check 為啟發式（未做 utility 模型判斷版）；deployment initiator 無產生點；
  bio/錢包/TG 真實實測待操作者帳號與資金；signer 為程序邊界非權限邊界

## 12. 調度框架 Phase 1–3（2027-01-01，main `5d1a5bc`）
- [done] Phase 1：task registry 四表＋task_events、lease/fencing、上下文包、前台受限
  工具集＋預路由、Cursor 背景化、記憶提案制、`dispatcher_enabled` 回退開關
- [done] Phase 2：選擇性回報、heartbeat 零呼叫掃描、審批 awakeable、提案鞏固
- [done] Phase 3：watchlist 巡檢＋晨間 digest（預設關）、stale steer-first、taint-lite
- [done] CTRB formal-dispatch1 96/100、override 0/13（證明 direct 不退化；派工路徑
  由 benchadapter `BENCH_DISPATCH=1` 調度模式量測，統計版未跑）
- [partial] 2027-01-01 審計 83 條（完全符合 14／部分 51／未實作 5／不符 7）後缺口
  修復進行中，判定待複審；前台瘦身 2–4k、歷史蒸餾、拆多 subagent 程式判準、
  全樹共享預算未實作（量測先行）
- [partial] 未部署、無真實帳號實測；裝置節點 delegate 未做
