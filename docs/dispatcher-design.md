# Dispatcher 設計：前台調度 agent ＋ 背景 subagent

> 狀態：Phase 1–3 已實作（2027-01-01，main `5d1a5bc`；CTRB formal-dispatch1 96/100、override 0/13，§11 調度題型整合測試在 `internal/pipeline/dispatch_tasktypes_test.go`）。Phase 2（選擇性回報＋heartbeat＋審批 awakeable）、Phase 3（主動推進＋taint-lite）落點與取捨見下。裝置節點 delegate 未做（有需求再做）、統計版 CTRB 未跑。2027-01-01 審計（`docs/dispatcher-audit.md`，83 條：完全符合 14／部分 51／未實作 5／不符 7／修訂已記錄 6）後進行缺口修復；本文件「審計後修訂記錄」一節記錄已修與刻意保留的差異；複審判定見 `docs/dispatcher-audit.md` 修復後複審節（完全符合＋修訂已記錄＝83，部分/未實作/不符歸零；剩餘差異皆為本節明文記錄的取捨）。
>
> 審計後修訂記錄（2027-01-01，修復完成並複審；逐項判定見審計文件）：
> - 投遞可靠性（M4）：回報路徑改為送出/注入成功後才標記 `delivered_at` 與 outbox sent（先前 claim 先於送出，崩潰/送出失敗即遺失）；heartbeat 真重投 pending outbox（逾 90 秒 grace，避免與進行中送出競態）並重放未投遞 terminal 任務的 handoff/failure inbox 事件。語意是 at-least-once：送出成功後、標記前崩潰可重複一則，不遺失。崩潰恢復實際路徑（L3）：啟動 Recover 掃 expired lease/queued/paused＋pending outbox terminal 投遞；heartbeat undelivered 掃描＋outbox sweep＋inbox replay 兜底；steer/question inbox 事件由 executor drain/awakeable 擁有，不由 heartbeat 重放。TG 入口訊息在 dispatcher 開啟時落 dispatch inbox（dedupe key `tg:<account>:<chat>:<msgID>`，重送丟棄；button callback 與合成訊息豁免、flag 關路徑不變）。
> - 量測（M2/M13）：benchadapter 新增路徑量測（`BENCH_MEASURE=1` 或 dispatch 模式的 `path_measures`）：direct/foreground_dispatch/subagent（含首 iter）/report/heartbeat_judge/utility/heartbeat_idle 分類，確定性估算口徑 runes/2（instruction+history+tool schema），provider 實際 prompt tokens 並列。前台瘦身 2–4k 目標在 bench 口徑下量測為：foreground_dispatch 首呼叫估算 2124 tokens（instruction 754＋history 258＋tool schema 1112，mock 工具、空記憶/短歷史）、subagent 首 iter 2286、report 1960、heartbeat_idle 0 呼叫（`TestBenchDispatchModeDrainsAndMeasures`，runes/2 估算）。生產口徑：前台 instruction 已瘦身（`buildInstructionForeground` 不帶 autonomy/排查程序與格式條款，量測 698→368 估算 tokens），但前台 15 工具 schema 估算 3564 tokens、instruction+schema＝3932 且 history 仍全量，首 iter 總量未達 2–4k 目標——schema 與 history 才是大頭，壓入目標需工具 schema 瘦身/history 窗口大改，列明文未達、不宣稱達標。日預算（M13）：未設定時 guard 以安全預設 500k 推導背景可用量並保留前台 20%，不再 0＝無限；iter_budget 實作（預設 20、上限 100，pre-iter 檢查超標進 paused）；全樹共享計數（tree token 合計＋`dispatch_token_ledger` 日帳，Asia/Taipei）；cursor/utility 無 provider usage，以 runes/2 估算入帳並註明。
> - per-chat single-writer（M15）：同 chat 前台 session 預設上限改為 1（`DefaultMaxConcurrentSessions=1`），投遞 flush 串行化；operator 明示設定 per-chat/global 上限（1..10）可放寬為平行 independent session，屬刻意 opt-in。subagent 平行不受影響（全域並發 2）。
> - flag 中途切換（M16）：`dispatcher_enabled` 切換不需重啟——heartbeat loop 常駐（`dispatch_heartbeat_seconds>0` 時），關閉時 tick 降為投遞收尾（due reports/outbox/inbox 重投照跑，既有任務完成投遞），不跑 claim nudge/主動巡檢/提案鞏固；重新開啟下一個 tick 恢復完整 heartbeat。`dispatch_heartbeat_seconds` 間隔值變更仍需重啟。工具面殘留：dispatch 工具仍註冊但 `dispatch_task` 在 flag 關時明確拒絕（刻意保留，工具面移除會使模型看不到拒絕理由）；claim loop 由 heartbeat enabled 路徑確保啟動且 `Manager.Start` idempotent（修既有重複 spawn 洩漏）。
> - 開關可見性（M17）：`GET /api/settings` 新增唯讀 `dispatch_settings`（每鍵 raw/effective/default，含 quiet/cap/timezone 與重啟需求說明）；布林解析統一為 `dispatch.ParseBoolSetting`（1/true/yes/on 與 0/false/no/off、空/無效回預設），pipeline、後台顯示與 `taint_lite_enabled` 工具層一致。quiet 明確 0,0＝停用深夜（未設定維持 0..7）。負值 `dispatch_proactive_daily_cap` 夾為 0（不再是無上限巡檢）。
> - bench 派工路徑（M20）：`BENCH_DISPATCH=1` 新增調度 bench 模式——mock 世界＋`dispatch_task/task_status/task_cancel/task_steer` 接真 pipeline 派工路徑，每題後 drain task registry，回應含 `dispatch_tasks`/`dispatch_drained`/`path_measures`，量任務完成＋handoff 而非 ack；預設行為不變。CTRB 調度題型入口與判讀方式見 `cmd/benchadapter/dispatch.go` 檔頭；崩潰恢復題型仍需 process-kill harness，未假裝涵蓋。先前 CTRB 96/94/95 只證明 direct 路徑不退化，不證明派工路徑——此證明範圍限制維持明示，待調度題型實跑後更新。
> - 決策層現況（M14，刻意保守、記錄理由）：規則層只認明示背景語（「背景查/派工/做完告訴我」等）與具名任務 status/cancel/steer，一般訊息維持 direct，避免打壞既有行為；routine/webhook 觸發不走 dispatch（維持既有 scheduler 路徑）；簡報完整性守門要求 goal＋done_criteria＋output_format 三者必填（AND，工具 schema 同步 required）；全域並發 cap 可由 `MaxSubagentsPerAccount` 設定覆寫預設 2，但硬夾制上限 8；拆多 subagent 程式判準 `ShouldSplitSubagents`（獨立＋可平行＋預估 >10 tool calls 才建議拆，預設單派）。
> - 相關性/時效判準（M21，已修）：`DecideReport` 補活躍 chat 判斷（群組結果屬其他 chat 時 defer、private 必浮）與時效（完成 10 分鐘內＋使用者近期活躍即時）；延後條件改回設計 OR（深夜或不活躍 >6h），推翻 Phase 2 的 AND 取捨；未知活動時間不再視為不活躍。
> - ask_person（M8）：dispatch 路徑的提問走 `task_question` park（waiting_input，不佔 goroutine）；非 dispatch 的 routine/一般 run 用 `ask_person` 仍是阻塞輪詢（預設 300s、上限 1800s）。此差異刻意保留：routine 無 task registry 列可 park，改形狀需 routine 進 dispatch registry，列已知差異待後續（複審確認保留，理由如上）。
> - 付款例外（L4）：「付款永遠私訊確認」有既有分級審批例外——operator 先前以 approve chat/always 建立的 grant 命中時，付款/ sudo 可自動核准執行（audit 留痕、後台可撤銷）；這是 operator 明示授權的延續，不是 subagent 自行批准。WalletConnect 付款請求（`wallet_connect_request_payment`）無確認卡：它不動用伺服器私鑰，由 operator 在自己手機錢包簽署，簽署本身即確認；本機熱錢包付款（payment_propose）仍走 intent＋私訊確認。
> - 實作多出設計（L7，補記）：後台 watchlist API `GET/DELETE /api/dispatch/watchlist[/{id}]`（唯讀檢視/刪除，管理走 `watch_manage` 工具，operator-only）；`dispatch_task kind=cursor` 統一入口（Cursor 背景任務與 subagent 同 registry）；deliver-notice inbox payload 已改合法 versioned envelope。常數清單（以程式為準，複審核實）：depth ≤2、全域並發 2、per-task token 預算預設 60k/上限 200k、timeout 上限 60 分鐘（subagent 預設 5 分鐘、cursor 35 分鐘、一般 10 分鐘）、上下文包 ≤6000 tokens（runes/2 估算）、合併窗 60s、progress 節流 60s、lease 90s、retry backoff 30s、stale 15m、queued-stuck 30m、deadline warn 30m、主動通知 cap 3/日、巡檢預算 20k、watch interval 預設 24h/最小 1h、handoff 摘要 ≤2000 runes、progress note ≤200 runes。
> - 安全修復（H1–H4）：cursor 派工要求 parent full-access 且非 read-only，否則拒絕不降級（Cursor 無 read-only 模式）；tainted 前台經 dispatch_task kind=cursor 外送 brief 列入 taint sink（kind=subagent brief 不出機不列）。subagent 空 allowlist＝預設最小集（逃生門唯讀工具強制併入、tg_send_*/send_buttons 永遠剝除且 gateway 層擋背景直發）；full-access 繼承只在 effective allowlist 內，預設集排除 wallet/browser/cursor/直發，明示 allowlist 可加（受 guard）；flag 關 legacy subagent 套同一最小集（刻意收緊，非 byte-for-byte 相容）。grant 綁定改呼叫端 chat/sender/task，廢除 ActiveChat 推斷。群組 full_access 只認 turn target 身分；任務操作權限：operator 私訊可管全帳號、群組內只管該群、member 同 chat＋同 sender、subagent 巢狀限同 chat，未授權回 not found。
> - 狀態/預算/事件（M1/M3/M6/M7/M9–M13）：progress_at 欄位判 stale（裸續租不刷新，executor 每工具/LLM checkpoint 真實回報 progress）；上下文包段預算強制＋總量 6k 硬上限（never-trim 超量截字註記）、pinned 不丟條目、selected/reply chain by-id 查回、歷史超預算確定性蒸餾保留 message id（零模型呼叫，可 hook utility）、parent plan 由 parent 列衍生。主動通知統一每日會計桶（stale/queued/patrol/deadline/digest 合計 ≤ cap，必報除外、stale-steer 不計、Asia/Taipei 日期）；patrol slot key 支援 interval <24h、guard 失敗不消耗。事件 payload v2（v1 可讀）補齊設計欄位。steer 只 append pending、先處理後標（at-least-once，崩潰可能重播一次不遺失）、brief_version 遞增、terminal steer 回錯誤；task_resume（paused/failed transient，permanent 需 force=true，可追加預算/attempts）。派工冪等鍵加序號（同訊息平行 distinct、retry 去重、terminal 後可重派；無 trigger/run 無去重身分明示）。fencing：reclaim 計入並發 cap、checkpoint 條件 insert 原子、owned 寫入帶 lease owner。taint grant 期限 chat 30 天/account 90 天（sudo/payment/memory 不設，舊 grant 空 expires_at 不過期）；once token 綁 account+chat+task+pattern，舊 token 失效。audit initiator/task_id 補齊、admin audit/grants 暴露 task_id/expires_at、直送通知寫 direct_notice audit。
> - 狀態機/等待/digest（L1/L2/L6）：同狀態轉移恆假、terminal 不可再轉移；保留額外轉移 queued→paused、running→queued（transient retry）、waiting_*→queued（signal）、waiting_*→paused（deadline park）、failed→queued（resume）。waiting 無/自由文字 deadline 預設 24h wake_at。digest claim 帶 10 分鐘 lease（崩潰可 reclaim 重送、空 digest 退 cap 且同日 proactive pass 會重算，零模型呼叫）、與延後彙報去重、衝突提案件數進 digest。

>
> Phase 2 實作落點：`internal/dispatch/report.go`（§7 判準純函數：必報/合併/沉默/延後＋巡檢異常模糊類 NeedsJudgment）、`internal/dispatch/heartbeat.go`（§8 純 DB 掃描：wake_at 到期、waiting 逾時 park、stale、未投遞回報、主動通知每日上限 3；無事零模型呼叫零發送）、`internal/pipeline/dispatch_report.go`（60 秒合併窗 batcher＋確定性彙報泡泡、深夜延後晨間/下次互動彙報、heartbeat loop 30s、審批 awakeable：waiting 任務問題直送 operator 私訊含按鈕、自然回覆/按鈕/answer/approve <task_id> signal 續跑、付款 intent 核准/拒絕 signal 停等任務、記憶提案鞏固佇列）。合併判斷呼叫：context-select 同一次呼叫新增 `dispatch_mode`＋`tool_categories`，tool selector 有類別提示時確定性窄化不再疊模型呼叫。progress 事件節流 ≥60s 或階段變化、預設沉默只寫 registry。回報引用原訊息（brief origin_msg_id）。設定：`dispatch_merge_window_seconds`(60)、`dispatch_heartbeat_seconds`(30)、`dispatch_quiet_start/_end`(0..7，Asia/Taipei)、`dispatch_report_judge=1`（模糊類合併一次 utility 判斷，預設關）、`dispatch_proposal_autoapprove=1`（無衝突提案 sleep-time 自動核准，預設關）。
>
> Phase 2 取捨/差異：
> - 合併窗不延遲孤單完成：同 chat 無其他 queued/running 任務時立即 flush；有 sibling 在跑才等窗（上限 60s）。多件彙報用確定性模板泡泡（零模型呼叫）並寫入歷史；單件維持前台合成 handoff。
> - 模糊判斷只剩「巡檢結果含異常字眼」一類；其餘全確定性。judge 預設關（免費額度），開啟時整批只打一次 utility。
> - 記憶提案鞏固是確定性 pass（去重、與 approved 相似≥0.6 bigram 判衝突留 operator、replaces_id 強制剝除）；`ApproveMemory` 加護欄：subagent 來源提案核准永不 supersede approved 值。衝突提案不自動核准、不進晨間彙報噪音，只在 heartbeat log 計數。
> - DBOS Go＋SQLite 評估結論：不引入。手刻版已通過 kill-9 恢復/lease fencing/冪等投遞實測；DBOS 的 deterministic replay 紀律與 LLM 非確定 loop 不合、schema 耦合進既有 DB、SQLite 恢復實證薄，收益不抵遷移成本。Phase 3 若多節點再評估。
> - retention：formal-dispatch1 retention 探測 1/6 失敗（f4-data-4）。本設計對策只有 §4.4 registry 真相＋進行中任務清單（Phase 1 已做），無 retention 專門機制；Phase 2 不硬修，待 CTRB 統計版（Phase 3）分辨噪音或機制退化再議。
>
> Phase 3 實作落點：`internal/dispatch/proactive.go`（關注清單 watchlist 表＋due/槽位冪等、主動動作會計、stale steer-first 判準、Feed digest due/渲染，純函數＋registry 查詢、零模型呼叫）、heartbeat 擴充（stale 先 steer subagent、再一窗未進度才通知 operator；queued 卡住 >30m 通知；deadline 30m 內/逾期 steer＋通知；全部 dedupe＋每日上限）、`internal/pipeline/dispatch_proactive.go`（watch_manage 工具 operator-only、巡檢派工 read-only＋initiator=heartbeat 走 §7 巡檢沉默判準＋每日上限預設 3＋per-patrol 預算 20k＋前台保留額 guard、晨間 digest 每日一次空內容沉默、taint park hook）、`internal/tools/taint.go`（taint-lite：people private_notes/vault/wallet 讀取標記 taint——per-run＋per-(account,chat) 2 小時滑動窗落 settings；對外傳送 sink＝tg_send_*/send_buttons 到其他 chat、message_bot 到其他帳號、cursor_task/followup 到外部 Cursor；scoped grant 沿用 approval_grants kind='taint' pattern 帶收件人、後台可查可撤、approve chat/always 建立、approve once 發 30 分鐘 once-token、背景任務 park waiting_approval 等 approve/deny signal、audit 全程留痕）。
>
> Phase 3 取捨/差異：
> - 主動巡檢＋digest 預設關（`dispatch_proactive_enabled=1` 才開，與 judge/autoapprove 同紀律）；stale steer-first 預設開（只 steer subagent 不吵 operator，`dispatch_stale_steer_first=0` 回 Phase 2 立即通知）。taint-lite 預設開（安全機制，`taint_lite_enabled=0` 關）。
> - Taint 不是完整追蹤引擎：browser 表單送出、bash 網路呼叫不在 sink 範圍（bash 沿用毀滅性/sudo 閘門）；記憶搜尋不算 source（核心功能，標了會癱瘓正常外送）；同 chat 傳送不攔（私人資料本就在該 chat 歷史）。
> - 裝置節點 delegate 未做（§10 原定有需求再做）；統計版 CTRB（3 runs＋第二模型）未跑，retention 1/6 仍待分辨。
>
> Phase 1 實作落點：`internal/dispatch`（registry/狀態機/lease-fencing/守門/預路由/上下文包/runner）、`internal/pipeline/dispatch.go`（派工/執行器/handoff 投遞/前台路由）、`internal/tools/dispatch.go`（dispatch_task/task_status/task_cancel/task_steer/task_question/task_approval_request/history_search）。feature flag：setting `dispatcher_enabled=0` 切回同步路徑（in-memory subagent＋阻塞 cursor_task）。
>
> 與設計的差異/取捨（Phase 1）：
> - 四表之外多一張 `task_events` append-only 轉移日誌（§5.1 要求事件落盤，§5.3 只列四表，取聯集）。
> - 前台是混合形狀：確定性預路由處理明確 status/cancel/steer（零模型成本）；明確背景訊號走受限前台工具集；一般訊息維持 direct 路徑行為相容（dispatch 工具可用、進行中任務清單注入），不強制所有回合都進受限前台，避免打壞既有 direct/cursor/planexec 行為。
> - 上下文包由 executor 在模型 run 前組裝並落盤（派工 ack 只做 create+claim），崩潰後重用已落盤包；legacy 記憶模式下規則切片已含全部 approved，retrieval top-k 只在 retrieval 模式啟用時跑，避免重複。
> - Cursor 背景 executor 內部仍同步跑既有 Cloud API poll（`cursor:launched` checkpoint 後重啟改續 poll 同一 agent，不重派）；本機 CLI 路徑重啟後若已開始且無 agent id，任務 paused 等 operator，不自動重跑避免重複改檔。
> - 工具 step checkpoint 以 `tool:<name>:<args-hash>` 語意名落盤，resume 時同一呼叫由 checkpoint 回覆一次；LLM step 以 `llm:<iter>` 落盤。付款審批閘門不變，subagent 付款/核准走 waiting_approval＋既有審批。
> - 記憶回寫提案制涵蓋 memory_propose/archival/core block/human update；提案 pending、永不 supersede operator 核准值。
> 目標形狀：前台調度 agent 收訊息、選擇性派給背景 subagent、依 subagent 狀態選擇性發送或定時追蹤（Muse／Grok 式），接上現有 pipeline，不重寫。
> 約束：Go 單 binary＋SQLite、MTProto 真人帳號、TG 唯一交互、模型走 free-relay 免費額度（xKiro 約 500K token/天量級），調度層 token 成本必須精打細算。

---

## 0. 結論先行

1. **不是從零蓋，是改造既有雛形。** 現有程式已有 `internal/pipeline/subagent.go`（背景 subagent＋併發上限＋結果注入）、`run_subagent` 工具、`internal/jobs/hub.go`＋`agent_jobs` 表、`session_router.go`（inject/new_session/ignore/cancel_or_modify）、`planexec.go`。缺的是：持久化 task registry、前台調度角色、上下文包（現 subagent 吃同 chat 全歷史）、選擇性回報策略、崩潰恢復。
2. **前台永遠保持控制權（agents-as-tools），不用 handoff。** 使用者面對的是單一助理人格；subagent 不直接對使用者發訊息，結果以 handoff 事件回前台，由前台決定怎麼說。開源框架共識一致（Claude Agent SDK、OpenAI Agents SDK、Google ADK、Mastra、Pydantic AI 皆收斂於此；純 LLM 群聊的 AutoGen 已被 Microsoft archive）。
3. **Subagent 不吃全歷史，吃「任務上下文包」。** 簡報式傳遞是跨框架共識（Claude 嚴格隔離、Pydantic task 必須自包含、LangGraph 只給需要的 state 欄位、CrewAI 委派強制填 task+context）。全歷史傳遞（OpenAI handoff 預設、AutoGen 群聊）對免費額度是反模式。
4. **Durable 形狀：顯式狀態機＋step checkpoint，不借 deterministic replay。** Temporal/Restate/DBOS/Hatchet 的共同核心是「有副作用的 step 完成就落盤、崩潰後從最後落盤點續跑」。LLM loop 非確定，硬套 replay 是淨負擔；tgbot 用 SQLite 四張表（tasks／task_steps／inbox／outbox）＋lease/fencing＋冪等鍵＋wake_at 手刻最小集。DBOS Go＋SQLite library 是唯一形狀接近的現成選項，但其實證薄、schema 耦合，列為 Phase 2 後的評估項，不先引入。
5. **成本紀律是設計的一等公民。** Anthropic 公開實證多 agent 約 15× token、贏面主要來自花 token。免費額度下預設串行或低並發（全域 subagent 並發 2）、全樹共享 token 預算、per-task 上限、結果截斷、調度判斷與既有 context-select/tool selector 合併成一次呼叫，不疊加固定稅。

---

## 1. 研究摘要：借什麼、不借什麼

### 1.1 Agent 框架

| 框架 | 調度機制 | 上下文傳遞 | 狀態/恢復 | 授權 | 對 tgbot |
|---|---|---|---|---|---|
| LangGraph（~47k stars） | 程式狀態圖、subgraph、supervisor 以 tool-calling 實作 | 共享 typed state＋reducer；Store 跨 thread 記憶 top-k 注入 | durable checkpoint＋`interrupt()` 暫停/resume（最強） | MIT | 借 checkpoint/interrupt 形狀映射 SQLite；不引入圖引擎 |
| OpenAI Agents SDK（~31.7k） | handoff（交控制權）vs agents-as-tools（保持控制） | handoff 預設全歷史，可 filter/recap 裁剪 | Session 存歷史，非 durable execution | MIT | 借二分法；全歷史預設不可借 |
| Claude Agent SDK | description 驅動派工、平行 subagent | 嚴格隔離，prompt 即唯一通道，只回最終訊息 | JSONL session resume，非通用 durable | 非 OSI 開源 | 派工協定最值得抄；15× token 模式不可當預設 |
| Google ADK（py ~22.8k／go ~9.2k） | transfer／AgentTool／Workflow graph 三分 | 共享 session state，`output_key`＋scope prefix（`user:`/`app:`/`temp:`） | session 持久化，checkpoint 保證未查證 | Apache-2.0 | 借 output_key＋scope＋event state_delta；Go 版可作 API 形狀參考 |
| Agno（~43.6k） | Team route/coordinate/collaborate | 記憶分層；team 上下文傳遞規格未查證 | 統一 DB 存 session/memory | Apache-2.0 | 借三模式命名、agentic vs always 回寫開關 |
| AutoGen（~62k，已 archive） | 多 agent 群聊廣播、Selector 選 speaker | 共享全 thread，成本二次成長 | 手動 save/load state | MIT | 反面教材：群聊廣播不可借；借 selector fallback、termination 顯式化 |
| CrewAI（~62.3k） | Flow（程式事件圖）包 Crew；委派 tool (task, context, coworker) | task output 通道、`context=[...]` 指定 | `@persist` 每步存 SQLite＋UUID resume/fork；`@human_feedback` 非同步暫停 | MIT | 借 Flow 包 Crew 分層、persist 形狀、委派三參數；不借角色扮演與全自動記憶 |
| Mastra（~30.4k） | supervisor，subagent 轉 tool；delegation hooks | fresh thread、messageFilter | suspend/resume 要求持久 storage | Apache-2.0（ee 除外） | 借 delegation hooks（派工前程式守門）、完整子結果預設不進 parent context |
| Pydantic AI（~22k） | 單一 `delegate_task(agent_name, task)` tool | 完全隔離，task 自包含；deps 共享、tools 預設不傳 | 無內建 durable | MIT | 成本治理最完整：全樹 usage_limits、per-delegate 上限、max_calls/depth、結果截斷、清單放 cached prefix |
| Letta（~25.9k） | sleep-time 背景 agent 策展記憶 | core blocks 常駐／recall 原始歷史／archival 語意庫三層 | agent 狀態持久化 | Apache-2.0 | tgbot 已有 Letta 式記憶；借 sleep-time 節奏與 MemFS 漸進揭露 |

證據提醒：stars 只代表關注度。長時間工作量化 benchmark 跨框架同口徑者未查證；Anthropic Research +90.2%（約 15× token）與 Letta sleep-time 省 5× test-time compute（作者自建 benchmark）是少數公開數字，皆為自述、需打折看。

### 1.2 Durable execution 基礎設施

| 系統 | 核心機制 | 可借概念 | 不可借 |
|---|---|---|---|
| Temporal（MIT） | Event history＋deterministic replay、durable timer、Signal/Query/Update、activity heartbeat | Signal/Query/Update 三分、heartbeat 帶 progress、timeout 分層、Continue-As-New | 多服務叢集、replay 紀律 |
| Restate（BSL server） | journal、Virtual Object keyed single-writer、Awakeable durable promise | per-chat single-writer、等審批＝awakeable、retry 耗盡進 paused | 多一個 stateful binary、replay 紀律 |
| DBOS（MIT library） | step checkpoint 逐列進你的 DB；同 DB transaction 才 exactly-once；Go SDK 支援 SQLite | 整個形狀（佇列/排程/訊息都是表） | 確定性要求、schema 耦合、SQLite 恢復實證薄 |
| Inngest（SSPL server） | step memoise、sleep/waitForEvent、NonRetriableError | step 語意名、retry 分類、start timeout、冪等鍵由業務衍生 | server＋Redis、callback 形狀 |
| Hatchet（MIT） | 普通 task（lease/retry）與 durable task（wait/spawn child＋checkpoint）分層 | 分層付成本、Memo、宣告式並發分組 | engine＋Postgres 平台 |

共同結論：exactly-once 對外部副作用不存在，所有系統都是 at-least-once＋冪等鍵；「已消耗額度的 LLM 結果絕不重打」是 checkpoint 在免費額度下的雙重價值。

### 1.3 產品形狀

- **Manus context engineering**（官方公開文）：append-only context、prompt prefix 穩定、工具 mask 不移除、大觀察寫檔只留摘要＋引用（壓縮可還原）、todo recitation 附 context 尾端、保留錯誤。幾乎全部適用；KV-cache 收益取決於 provider，免費中繼是否吃得到未查證，不搬數字、只借紀律。
- **OpenBot**（CopilotKit，alpha）：副作用單一 gateway——policy 檢查→先寫 audit→執行；approvals 四態 allow/ask/handoff/deny；routines 由 worker 觸發走同一 run 路徑。借順序與四態，不借多 container 部署。
- **Teleton**（tgbot 原參考，v0.x）：Tool RAG top-K、observation masking、heartbeat 喚醒＋清單檔＋沒事沉默、群組 debounce、群組不寫長期記憶。借行為設計；其 durable 語意未查證，不假設。
- **nanoMuse**（本地比較文件 `continuous-task-reliability/NANOMUSE_VS_TGBOT.md`）：Sentinel taint＋scoped grant、memory as files、Feed/Goals 形狀值得借概念（GPL，只借概念自行實作）；其無 benchmark、無 MTProto/錢包，不能取代。
- **Claude Code／Grok Build 公開文件**：subagent 獨立 context、clean context 啟動（parent 須給足背景）、foreground/background、便宜模型探索/貴模型決策、並發與深度上限、背景完成以通知回 parent。消費級 Grok Bot 調度內部未查證，不引用外洩資料。

---

## 2. 現況接點（盤點結論）

現有雛形與缺口（檔案路徑以 main `373f425` 為準）：

**已有、複用：**
- `internal/pipeline/subagent.go`：`spawnSubagent` 非阻塞回 job_id、per-account 併發上限（預設 5）、巢狀深度 ≤3、完成後 `deliverSubagentResult` 注入 steering 或喚醒新 turn。
- `internal/tools/subagent.go`：`run_subagent` 工具。
- `internal/jobs/hub.go`＋`agent_jobs`/`agent_job_steps`：job 狀態/步驟/取消/SSE/後台頁（觀測記錄，只留 500 個）。
- `internal/pipeline/session_router.go`：執行中訊息路由 inject/new_session/ignore/cancel_or_modify（steering）。
- `internal/agent/planexec.go`：plan-execute-replan；`Runner.Run`（ReAct ≤20 iter）與 `Runner.Generate`（utility 單發）。
- 記憶/context：instruction 三層、現行規則區塊（≤6000 runes）、版本鏈（status/superseded_by/valid_from）、失效 span 物理剔除（elision）、G5 動態注入、pinned_state、compaction、retrieval top-k、volatile tail recite。典型一回合 input 約 5–20k tokens。
- 工具閘門：72 內建工具＋MCP、category/full_access/readOnly 過濾、tool selector 載入窄化、audit-first、付款 intent＋operator 私訊確認、工具錯誤四分類降級。
- scheduler：interval/cron/run_at/event/webhook 五種觸發、30s tick；sleep-time 記憶鞏固。

**缺口、要補：**
- 無持久化 task registry：subagent queue、activeSession、chatQueue、steering 全在記憶體，重啟即失且無通知；`agent_jobs` 無 parent/child 欄位。
- Subagent 吃同 chat 全歷史（`buildHistoryBatch`），成本高、與 parent 同時 compaction 互相干擾。
- `deliverSubagentResult` 把合成訊息設 `IsOperator=job.fullAccess`，背景結果升格 operator 身分；audit initiator 無 subagent、記 unknown。
- Subagent timeout 寫死 5 分鐘、無查詢/取消工具、無進度回報、結果全文注入 parent 歷史永久留存。
- Cursor 派工同步阻塞在 agent loop（`cursor_task`），不是背景工作。
- 每回合固定稅：context-select＋tool selector＋主 loop 每 iter 重送 ~10k tokens；調度判斷若再疊一層，延遲與 token 雙漲——必須合併。
- 併發安全債：`Service.active` 每 account 只記一個 run；`tools.Deps` 共享可變狀態靠每 run 建新 Deps 避 race；同 chat 多 session＋subagent 同時 compaction 無鎖。
- 文件落後：`docs/architecture.md`/`tickets.md` 停在 2026-12-20 v1。調度層若改「TG 唯一交互」或審批模型，需新 ADR（本設計不改這兩者，原則上不需新 ADR，但建議補一份調度 ADR 記錄取捨）。


---

## 3. 整體架構

新包 `internal/dispatch`，pipeline 只留接點（`pipeline.go` 已 2052 行、Service 195 方法，調度邏輯不塞回去）。

```
Telegram updates
  → pipeline.OnMessage（gate / 落 messages / operator 指令 / ask reply，維持現狀）
  → enqueue + debounce（維持現狀）
  → flush → processSession
      ├─ [合併判斷] 一次 utility/decision 呼叫產出：
      │    should_handle / mode(direct|dispatch|plan) / task_summary / ack_text
      │    / selected_message_ids / tool 類別提示   ← 取代現 context-select＋tool selector 兩次呼叫
      ├─ direct：runAgent（現路徑，短任務/聊天）
      └─ dispatch：前台 run（受限工具集）或確定性 ack
            ├─ 建 agent_tasks 列（落盤）→ 回 ack 泡泡（「已開工，做完跟你說」）
            └─ Subagent Runner（背景 goroutine，lease claim）
                  ├─ 組任務上下文包（§4）
                  ├─ pipeline.runAgent（複用，historyOverride＝上下文包）
                  ├─ step checkpoint 落 task_steps（每 LLM/工具呼叫後）
                  └─ 完成/失敗/提問 → 寫 inbox 事件 → 喚醒前台
  → 前台收 inbox 事件 → 回報策略（§7）→ 發送 / 合併 / 沉默
Scheduler tick（現 30s）→ Heartbeat（§8）：掃 wake_at 到期、stale lease、未投遞結果
```

### 3.1 元件與接點

| 元件 | 職責 | 複用 | 新增 |
|---|---|---|---|
| Dispatcher（前台） | 收訊息、判斷 direct/dispatch、派工、收結果、決定回報 | `processSession` 接點、context-select 輸出形狀、progressForwarder ack/edit | `internal/dispatch`；per-run 工具 allowlist 進 `runOptions`；foreground instruction 段（條件渲染，`toolAvailability` 機制已有） |
| Task Registry | 任務狀態唯一真相 | `agent_jobs` 作觀測層（加 `parent_job_id/task_id`） | 新表 `agent_tasks`（§5.3） |
| Subagent Runner | claim 任務、組上下文包、跑 runAgent、checkpoint、投遞事件 | `pipeline.runAgent`（不要直接用 `agent.Runner.Run`，會繞過 budget/jobs/tools/history/後處理）、jobs.Hub 取消 | lease/fencing、step checkpoint、上下文包組裝、initiator=subagent 投遞 |
| Memory/Context 組裝 | 上下文包（§4） | 現行規則、版本鏈、elision、pinned_state、retrieval、recite、G5 分類 | 上下文包組裝器、記憶提案佇列 |
| 回報策略 | 結果浮上來判準（§7） | 多泡泡、typing pacing、steering 注入 | delivered 去重、合併窗、沉默判準 |
| Heartbeat | 定時追蹤（§8） | scheduler 30s tick、routine 觸發 | wake_at 掃描、stale 偵測、無事零模型呼叫 |
| 審批閘門 | 付款/對外/毀滅性（§9） | payment_intents、approval_grants、audit-first、敏感路徑封鎖 | awakeable 形狀的等待點、taint-lite |

### 3.2 前台的兩種形狀（建議混合）

1. **確定性預路由（零模型成本）**：明顯短任務（問候、查狀態、取消任務、operator 指令）與明顯長任務（routine 觸發、已建 task 的追問）用規則直接分流。
2. **前台 agent（受限工具集）**：需要判斷時，前台跑一個輕量 run，工具只給 `dispatch_task`、`task_status`、`task_cancel`、`task_steer`＋唯讀查詢（記憶搜尋、歷史搜尋），不給 bash/browser/wallet。前台 instruction 明示：能直接答就直接答；需要多步工具/長時間/平行探索才派工；派工簡報必須自包含。前台 input 用瘦身組裝（§4.4），目標 2–4k tokens/回合，而非現行 ~10k。
3. 合併判斷呼叫（context-select＋tool selector＋dispatch mode 一次 utility/decision）只在 selective/群組未被 @ 等現行需要判斷的路徑跑；operator 私訊被 @ 的直達路徑不加這次呼叫，前台 agent 自己判斷。

---

## 4. 上下文帶入設計（重點）

### 4.1 原則

- Subagent 看不到 parent 對話；唯一通道是**任務上下文包**（Claude/Pydantic 共識）。簡報漏寫就做錯，所以簡報是固定結構、由程式組裝骨架＋前台填任務欄位，不靠前台自由發揮整段。
- 程式先挑記憶，不讓 subagent 翻全歷史，也不全交給前台 LLM 挑（LangGraph Store top-k＋core 常駐的形狀，tgbot 已有 retrieval 與現行規則，複用）。
- 失效標記沿用：上下文包內任何歷史原文先過 elision（supersede span 物理剔除），現行值以現行規則區塊為準——CTRB 已驗證這條（override 0/13），subagent 路徑不另開後門。
- 大結果不進上下文：工具大輸出寫檔/`tool_results`，包內只留摘要＋引用 ID（Manus 檔案外部化＋現行 observation masking）。

### 4.2 上下文包組成（固定結構）

```
[任務簡報]        前台填：目標、完成判準、產出格式、禁止事項、deadline
[現行規則切片]    程式組：與任務 scope 相關的 hard 規則全帶＋explicit/guide 依 scope 過濾
                  （複用 classifyRule；格式區規則僅 generate 類任務帶，沿用 G5 分類）
[相關記憶]        程式挑：retrieval top-k（預設 6 條/1200 runes，沿用現行參數）
                  ＋ pinned 記憶；每條帶 [生效時間] 與來源 ID
[近期歷史窗]      程式挑：selected_message_ids 命中訊息原文（elision 後）
                  ＋最近 N 則（預設 10）＋ reply chain；不是摘要後全歷史
[任務狀態]        pinned_state digest＋parent task 的 plan/todo（recitation 形狀）
[身分與權限]      發話者身分卡（people，private_notes 僅 operator 任務）、
                  工具 allowlist、full_access/read_only、預算（token/時間/iter 上限）
[回報契約]        結果格式（摘要上限、產出物引用方式）、提問方式（§5.2 question 事件）
```

大小預算：上下文包總量目標 **≤ 6k tokens**（現行全歷史路徑 ~10k 起跳且隨歷史成長）；簡報 ≤800、現行規則切片 ≤1500、相關記憶 ≤1200 runes、歷史窗 ≤2000、其餘 ≤1000。超限時程式依序裁剪：歷史窗最舊→相關記憶低分→guide 規則，hard 規則與簡報永不裁。裁剪留痕（包內註記省略了什麼，subagent 需要時可用唯讀工具查回——給它 `memory_search`/`history_search` 唯讀工具作逃生門，比預先全塞便宜）。

### 4.3 怎麼挑相關記憶

三路合併、確定性優先：
1. **Scope 命中**：任務標籤（前台派工時填 topic tags）與記憶 tags/scope 比對，hard 規則全帶。
2. **Retrieval top-k**：以任務簡報為 query 走現行 embedding＋CJK 2-gram 混合檢索（3s timeout 退關鍵字、MutationVersion 快取失效沿用）。
3. **Pinned**：pinned 記憶與 pinned_state 永遠帶 digest。
挑選結果連同分數寫進 task 列（可稽核「為什麼帶這條」）。不做 LLM 二次挑選（成本）；只有簡報含糊時前台才在派工前用一次 utility 改寫 query（可選，Phase 2）。

歷史蒸餾：預設不摘要、給原文窗（原文比摘要可靠且省一次呼叫）；只有歷史窗超預算時才用 utility 摘要被裁掉的部分，並保留 message ID 引用可查回（壓縮可還原）。摘要產物存 task 列，崩潰恢復重用、不重打。

### 4.4 前台上下文（與 subagent 不同）

前台要的是「全局狀態感」，不是全歷史：
- 現行規則區塊（沿用）、近期歷史窗（最近 10–20 則＋摘要）、pinned_state digest。
- **進行中任務清單**（registry 查詢結果：id、標題、狀態、已跑時間、進度註記）——這是前台能回答「做到哪了」、避免重複派工的關鍵，且是確定性資料、零模型成本。任務狀態以 registry 為準，不靠模型回憶（retention 噪音教訓）。
- 最近完成未投遞結果的摘要（回報策略輸入）。
前台 instruction 瘦身：不帶 72 工具說明（只帶調度工具）、不帶格式區規則（除非本回合要生成長文）、persona 只放指標。目標 input 2–4k tokens。

### 4.5 Subagent 回寫記憶

- **提案制，不直接寫 approved。** Subagent 的記憶寫入（core/archival 工具）一律落 `memories` pending＋來源 task_id；sleep-time 鞏固或 operator 核准後生效。理由：背景任務並行寫入＋last-write-wins 會重演 override 事故；CTRB 證明版本鏈紀律有效，不開後門。
- 例外：任務自身狀態（plan/todo/進度）寫 task 列與 pinned_state 的 task 區，不進長期記憶。
- 衝突處理：提案與現行 approved 衝突時，鞏固階段走既有 supersede 路徑（bigram 相似度找舊值、operator 變更優先）；subagent 提案永遠不能 supersede operator 核准值，只能並列待審。
- 跨 subagent 共享：只透過 registry（任務狀態）、pinned_state、已核准記憶三個確定性通道；不共享對話、不共享未核准提案。隔離預設，共享要顯式（parent 派工時把 sibling 結果摘要放進簡報）。

---

## 5. 調度與 subagent 溝通協定（重點）

### 5.1 狀態機

```
queued → running → done
              ├→ waiting_input（等 operator/外部回覆，awakeable）
              ├→ waiting_approval（付款/敏感工具）
              ├→ paused（預算耗盡/retry 耗盡/operator 暫停）
              ├→ failed（不可重試錯誤）
              └→ cancelled（operator/前台取消）
queued → cancelled（未開始直接取消）
waiting_* → running（signal 喚醒）/ cancelled / failed（逾時）
paused → queued（operator resume）/ cancelled
```

- 每個狀態轉移寫 `task_events`（append-only），task 列存當前狀態＋version（樂觀鎖）。
- `waiting_*` 不佔 goroutine：runner 退出、狀態落盤，signal 進 inbox 後重新 claim（Restate awakeable／LangGraph interrupt 形狀）。
- 逾時：waiting 有 `wake_at` deadline，Heartbeat 掃到逾時轉 failed 或 paused 並通知前台，不無限等。

### 5.2 訊息格式（事件，非自由文字）

所有溝通走 inbox 事件表，payload JSON、schema 版本化：

| 事件 | 方向 | 關鍵欄位 |
|---|---|---|
| `dispatch` | 前台→registry | task_id（冪等鍵）、簡報、上下文包引用、工具 allowlist、預算、deadline、delivery_mode |
| `progress` | subagent→前台 | task_id、進度註記（≤200 字）、已用 token/iter；節流（≥60s 或階段完成才發） |
| `question` | subagent→前台 | task_id、問題、選項（可選）、等待 deadline；轉 waiting_input |
| `handoff` | subagent→前台 | task_id、結果摘要（≤2000 字，超限截斷＋全文引用）、產出物引用、記憶提案 ID 清單、已用預算 |
| `failure` | subagent→前台 | task_id、錯誤分類（transient/permanent/budget/permission）、已完成 step、建議（retry/resume/abandon） |
| `steer` | 前台→subagent | task_id、改需求內容；running 時在 step 邊界注入（複用 steering DrainSteering），waiting 時直接改簡報 |
| `cancel` | 前台→subagent | task_id、原因；running 時 ctx cancel＋等 step 邊界收尾寫 checkpoint |
| `approval_request` | subagent→閘門 | task_id、動作、參數摘要、風險級；轉 waiting_approval |

同步/非同步邊界：派工同步落盤即回（前台立刻能 ack）；執行全非同步；前台查狀態是唯讀 query（查 registry，不進 inbox、不擾動執行——Temporal Query 形狀）；改需求/取消是 update（驗證後寫事件、回結果——Temporal Update 形狀）；TG 新訊息、operator 確認、排程觸發、subagent 完成都是 signal（先落 inbox 再處理）。

### 5.3 落盤表（SQLite 新增）

```sql
agent_tasks(
  id, parent_task_id, parent_job_id, job_id,          -- job_id → agent_jobs 觀測層
  account_id, chat_id, chat_type, sender_id, initiator, -- initiator: operator/person/routine/heartbeat/dispatch
  kind,            -- foreground/subagent/routine/cursor/handoff
  status, version, -- 樂觀鎖
  title, brief_json, context_pack_json,                -- 簡報與上下文包（恢復重用不重組）
  tool_allowlist_json, read_only, full_access, depth, priority,
  model_profile_id, token_budget, token_used, iter_budget,
  result_summary, result_ref, error_class, error_text, progress_note,
  lease_owner, lease_until, attempts, max_attempts,
  wake_at, deadline_at, delivered_at, delivery_mode,   -- steer/wake/notify_only/silent
  idempotency_key UNIQUE, created_at, started_at, finished_at)
task_steps(task_id, step_name, seq, input_digest, output_summary, output_ref,
           error_text, token_used, created_at, UNIQUE(task_id, step_name))
inbox(id, account_id, chat_id, task_id, kind, payload_json, dedupe_key UNIQUE,
      status, created_at, processed_at)
outbox(id, account_id, chat_id, task_id, payload_json, dedupe_key UNIQUE,
       status, created_at, sent_at)
```

- `task_steps.step_name` 用穩定語意名（`llm:3`、`tool:bash:2`、`plan:step-2`），不用純序號，程式改版插入 step 不錯位（Inngest 教訓）。每 LLM/工具呼叫完成後寫一列；大輸出存 `tool_results`/檔案、列裡只存引用。
- 冪等鍵：TG 入口 `(chat_id, message_id)`；派工鍵由前台產生（`dispatch:<parent_msg_id>:<序號>`），重複派工同鍵回原 task；step 副作用鍵 `task_id+step_name`。TG 發訊無原生冪等鍵，靠 outbox intent 先寫、送出標記，接受 at-least-once、窗口最小化。
- Lease/fencing：claim 時寫隨機 `lease_owner`＋`lease_until`（預設 90s，長工具 heartbeat 續租帶 progress）；寫 checkpoint/狀態必須帶 lease token 比對，過期舊執行者寫不進；attempts 在 claim 時 +1，毒任務耗盡進 paused/dead。
- 崩潰恢復：啟動掃 `running` 且 lease 過期→依最後 checkpoint 續跑或轉 paused 通知；`queued` 直接 claim；`waiting_*` 等 signal/deadline；inbox 未處理事件重放。已完成 step 不重打（省額度核心）。

### 5.4 求助、審批、打斷語意

- Subagent 提問：發 `question`→waiting_input→前台判斷：能自己答（查記憶/歷史）就 steer 回答案；需 operator 就轉發 TG（引用任務標題），operator 回覆經 inbox resolve。等待期間不耗額度。
- 審批：付款/敏感工具走既有閘門（§9），subagent 轉 waiting_approval，operator 私訊確認後 signal 喚醒續跑——不是 goroutine 阻塞輪詢（現 ask_person 最長阻塞 1800s 是要改的形狀）。
- 改需求：`steer` 事件；running 在 step 邊界注入（現 steering 機制），並更新簡報版本；語意是「補充/修正」不是重開，subagent 須在下一個 progress 回報確認收到。
- 取消：`cancel`→ctx cancel→step 邊界寫 checkpoint 後轉 cancelled；已發生的副作用不補償（訊息已發不可逆，saga 價值低），handoff 註明已完成部分。
- 續作：paused/failed（transient）可 resume，從最後 checkpoint 續跑，預算可追加（operator 決定）。


---

## 6. 調度決策與 token 成本

### 6.1 決策策略

判斷分三層，便宜的先擋：

1. **規則層（零成本）**：問候/短答/查任務狀態/取消→direct；routine/webhook 觸發→dispatch；含明顯長任務訊號（「研究/整理/跑/監控/之後提醒」＋工具需求）→dispatch 候選。
2. **合併判斷呼叫（一次 utility/decision）**：selective 群組路徑沿用，輸出加 `mode` 欄位；不新增呼叫次數。
3. **前台 agent 判斷**：operator 私訊直達路徑，前台自己決定 direct 答或 dispatch；派工經程式守門（Mastra delegation hooks 形狀）：預算檢查、工具權限、深度 ≤2（現 ≤3 收緊）、全域並發、簡報完整性（目標/判準/產出格式缺一退回前台補）。

拆多個 subagent 的判準（Anthropic 縮放原則）：只有真正獨立、可平行、且單任務預估 >10 tool calls 才拆；預設單派。平行上限全域 2（免費額度），研究型任務才允許 operator 明示放寬。

### 6.2 Token 成本估算（free-relay 約束）

現況量級：典型回合 input ~10k tokens、每訊息模型呼叫 2–8 次（context-select＋tool selector＋主 loop）。xKiro 約 500K token/天。

調度後目標量級（估算，需實測校準）：

| 路徑 | 呼叫 | Input 量級 | 說明 |
|---|---|---|---|
| direct 短答 | 1 | 2–4k | 前台瘦身組裝，不帶全工具說明 |
| dispatch ack | 1（前台） | 2–4k | 派工即回，不等結果 |
| subagent 執行 | 3–10 iter | 首 iter ≤6k（上下文包），後續每 iter 重送 context 靠 prefix cache 攤提 | 現行全歷史首 iter ~10k 且隨歷史成長 |
| 結果回報 | 0–1 | 2–4k | 確定性模板可零呼叫；需合成才呼叫前台 |
| heartbeat 無事 | 0 | 0 | 純 DB 掃描 |
| heartbeat 有事 | 1 utility | ≤2k | 只判候選事件 |

節省來源：前台瘦身、上下文包取代全歷史、合併判斷呼叫、結果截斷、已完成 step 不重打。新增成本：派工簡報生成（前台輸出的一部分，無額外呼叫）、progress/回報判斷（確定性優先）。每日預算治理：全樹共享計數（Pydantic 形狀）——account daily budget 之下，per-task 預算（預設 60k tokens、operator 可調）、前台保留額（每日額度 20% 只給前台 direct，背景任務不能餓死前台）；預算耗盡 task 進 paused 等人，不無限燒。

---

## 7. 選擇性回報策略

結果浮上來判準（確定性規則優先，utility 只判模糊案例）：

| 判準 | 規則 |
|---|---|
| 相關性 | 結果所屬 chat＝當前活躍 chat，或 operator 私訊任務→必報；群組背景任務→只報該群組 |
| 時效 | 完成後 10 分鐘內且使用者在線（近期有訊息）→即時；深夜/長時間無互動→合併進下次互動或晨間彙報（routine） |
| 去重 | `delivered_at` 標記＋dedupe_key；同一結果只報一次，steering 注入過的不再發泡泡 |
| 合併 | 同 chat 60 秒內多個完成→合併一則彙報（標題清單＋各自一句摘要） |
| 沉默 | progress 預設不發（只寫 registry，前台被問才答）；失敗但已自動 retry 成功→不報；read_only 巡檢無異常→不報 |
| 必報 | 失敗需人處理、waiting_input 提問、付款審批、operator 明示「做完告訴我」 |

Telegram 呈現：ack 用短泡泡（「收到，開工了」）＋可選進度訊息 edit（progressForwarder 已有）；結果回報引用原任務訊息（reply），長結果摘要先行、全文以檔案/連結附上；多泡泡節奏沿用，程式碼整段不拆（既有修復）。前台合成回報時只看 handoff 摘要，不看 subagent 全過程（Mastra 預設不塞完整子結果）。

---

## 8. Heartbeat／定時追蹤

- 喚醒來源：現 scheduler 30s tick 複用；掃描 `wake_at<=now` 的 task（retry 退避、waiting 逾時、排程任務）、lease 過期的 running、inbox 未處理、outbox 未送、routine 到期。
- 無事零成本：純 SQL 掃描，無候選不呼叫模型（Teleton heartbeat「沒事保持沉默」的紀律，但頻率用 tick＋事件驅動，不用固定 60 分鐘模型喚醒）。
- 有事才判斷：候選事件先過確定性規則（§7 必報/沉默），模糊的才一次 utility 判斷，批次合併。
- 主動推進（Phase 3）：heartbeat 清單（operator 維護的關注事項，存 settings/檔案）＋未完成 task 檢查；發現 stale（running 無 progress >15 分鐘）→前台通知或自動 steer 詢問 subagent。主動訊息頻率上限（預設每日 ≤3 則非必報），避免騷擾。

---

## 9. 安全與審批

- 工具權限分級：前台只有調度＋唯讀；subagent allowlist 由派工時決定、程式守門核准，預設最小集；wallet/host/browser 類工具需 full_access chat 或 operator 任務，且付款永遠走既有 intent＋私訊確認（ADR-0004 不變），subagent 不能自己批准。
- 副作用單一 gateway 沿用（OpenBot 順序）：policy 檢查→audit intent→執行→audit finish；initiator 補 subagent/dispatch，不再記 unknown；audit 帶 task_id 可追溯整棵任務樹。
- Taint-lite（nanoMuse Sentinel 概念，輕量版）：task 讀過私人資料（people private_notes、vault、錢包）後，對外傳送類工具（send message to other chat、webhook、email 類）強制審批；授權以 scoped grant 記錄（限收件人/範圍/期限、可撤銷），複用 `approval_grants` 形狀。不做完整 taint 追蹤引擎，Phase 3 評估。
- 群組邊界沿用：accepted chats 才處理、群組只能發起不能批准、群組任務不寫長期記憶（Teleton 投毒防護，現提案制已覆蓋大半）、operator 在群組發話整批 full_access 的現行行為在調度層收緊為「任務層級 full_access 只認派工者身分」。
- 深度/並發/預算護欄：depth ≤2、全域並發 2、per-chat 前台 single-writer（同 chat 同時一個前台 turn，subagent 可並行但結果投遞串行化）、max iter/token/時間三上限。

---

## 10. 分階段落地

### Phase 1：MVP 調度層（先解決「不卡前台＋不遺失」）
- `agent_tasks`/`task_steps`/`inbox`/`outbox` 表＋lease/fencing＋冪等鍵；spawn 先落盤再啟動，啟動恢復掃描。
- 上下文包組裝器取代 subagent 全歷史；結果 handoff 摘要投遞、initiator 修正、audit 補 task_id。
- 前台受限工具集＋dispatch/task_status/task_cancel 工具；確定性預路由＋ack。
- Cursor 派工改背景 task（`cursor_task` 同步阻塞改 dispatch）。
- 驗證：kill -9 中途恢復測試（step 不重打）、CTRB 擴充題型（見 §11）跑 formal 對照、token 量測。

### Phase 2：回報策略＋Heartbeat＋審批 awakeable
- 選擇性回報（去重/合併/沉默/必報）、progress 節流、晨間彙報 routine。
- Heartbeat 掃描（wake_at/stale/逾時）、waiting_input/approval 非同步等待取代阻塞輪詢。
- 合併判斷呼叫（context-select＋tool selector＋mode 一次）。
- 記憶提案佇列＋sleep-time 鞏固整合。
- 評估 DBOS Go＋SQLite 是否值得引入（同題 kill -9 比較手刻版）。

### Phase 3：主動性＋taint＋多節點
- Heartbeat 主動推進清單、Feed/Goals 形狀彙報。
- Taint-lite 完整化、scoped grant 管理後台。
- 裝置節點 delegate（手機/桌面，nanoMuse hub 形狀）——有需求再做。
- 統計版 CTRB（3 runs＋第二模型）量調度層長期可靠性。

### 風險與取捨
- **複雜度**：調度層是新狀態機＋四張表，pipeline 已大；新包隔離、每階段可獨立回退（feature flag 切回同步路徑）。
- **成本反噬**：判斷呼叫疊加會吃掉節省；合併呼叫與確定性優先是硬紀律，每階段量 token 對照。
- **簡報漏寫**：上下文包太瘦 subagent 做錯；逃生門唯讀搜尋工具＋提問事件兜底，CTRB 題型要量「簡報不足率」。
- **未部署現實**：tgbot 從未真實部署，調度層行為（群組 steering、真實延遲）只能 bench 驗證；Phase 1 後應先小規模真實部署再進 Phase 2。
- **文件債**：architecture.md 落後；調度層落地時同步補文件與 ADR。

---

## 11. 驗證方式（CTRB 擴充）

在現有 formal 100 題外新增調度題型（benchadapter 需在每題後 drain task registry，量測語意先定：量「任務完成」不是「前台 ack」）：

1. **長任務不卡前台**：派長任務後立刻問短問題，前台回覆延遲與正確率。
2. **打斷續作**：任務執行中改需求（steer）、取消、取消後重派不重複副作用。
3. **選擇性回報**：多任務同時完成，必報/合併/沉默判準正確率、重複投遞次數。
4. **崩潰恢復**：任務中途 kill process，重啟後續跑、已完成 step 不重打、結果只投遞一次。
5. **上下文包充分性**：需要舊記憶/現行規則的背景任務，override/retention 在 subagent 路徑同樣成立。
6. **預算護欄**：超預算任務進 paused、前台保留額不被背景餓死。

判準沿用 CTRB 紀律：deterministic scorer、跑前定案、環境事故與機制退化分開標。

---

## 附錄：來源

框架：LangGraph interrupts/memory 官方文件、OpenAI Agents SDK sessions/handoff 文件、Claude Agent SDK subagents 文件、Google ADK（adk-go repo）、Agno memory 文件、AutoGen selector/state 文件、CrewAI Flows 文件、Mastra subagents 文件、Pydantic AI harness subagents 文件、Letta sleep-time 論文（arXiv:2504.13171）。
Durable：Temporal/Restate/DBOS/Inngest/Hatchet 官方文件與分析（DBOS exactly-once 限定、Inngest best practices、Hatchet durable tasks）。
產品：Manus context engineering 公開文、OpenBot 架構文件、Teleton repo、Claude Code/Grok Build subagents 公開文件、nanoMuse 比較文件（本地）。
現況：tgbot main `373f425` 程式盤點（pipeline/subagent/session_router/jobs/memory/letta/tools/scheduler 模組）。
