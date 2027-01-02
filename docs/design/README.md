# tgbot 設計文件（docs/design）

> 狀態：2027-01-02 補齊；同日 authz 核心（admission/policy/mandate/revalidation/observe/subscription/attention）實作並接線 pipeline，差異清單 #4–#9、#11–#14、#21、#25–#28 翻已實作。形狀借 dsh-superagent-prototype 的編號文件紀律（概念借用，MIT；比較見 `continuous-task-reliability/DSH_VS_TGBOT.md`，不在本 repo），內容以 tgbot 現有實作為準：Telegram 真人帳號、長期記憶、錢包、Cursor 派工、free-relay 免費模型。既有文件不取代：`docs/architecture.md`（定案與模組）、`docs/dispatcher-design.md`（調度 Phase 1–3 細節與審計後修訂）、`docs/dispatcher-audit.md`（83 條審計與複審）、`docs/adr/0001`–`0006`（決策紀錄）、`GLOSSARY.md`（術語唯一定義處）。

## 索引

| 編號 | 文件 | 回答的問題 |
|---|---|---|
| 000 | [哲學與原則](000-philosophy-and-principles.md) | 為什麼這樣切、不可退讓的原則 |
| 001 | [領域模型](001-domain-model.md) | Source→Trigger→Eval→Ticket＋Mandate→Assignment 對映到什麼實體、誰是唯一寫入者 |
| 002 | [授權](002-authorization.md) | 誰能讓 agent 做事、授權如何隨時間存續（admission table、Policy、Mandate、observe→auto） |
| 003 | [執行](003-execution.md) | worker slot、人的保留槽、ack 上限、Subscription fan-out、follow-up ownership、handback |
| 004 | [記憶與上下文](004-memory-and-context.md) | 長期記憶、現行規則、上下文包如何正式建模 |
| 005 | [安全邊界](005-security-boundaries.md) | taint、付款、shell 審批的邊界在哪、哪裡不是邊界 |
| 006 | [後台 attention panel 與 stage](006-admin-attention-and-stages.md) | 後台只顯示需要人的事、stage 由等待對象決定 |
| 007 | [部署與開關](007-deployment-and-switches.md) | 單 binary 部署、每個開關的預設與生效方式 |
| 008 | [Rejected concepts](008-rejected-concepts.md) | 逐項講為什麼不要某概念（借與不借） |

閱讀順序：000→001→002 是骨架；003–006 可獨立讀；007 是操作面；008 是取捨帳本，改設計前先查有沒有被拒絕過。

## 與現有實作差異清單

標記：**已實作**＝程式已有且有測試/審計證據；**本次補**＝本次只補設計文件與術語，行為未變；**延後**＝設計已定、實作未做，動工前需另開任務。不要把「本次補/延後」讀成已上線。

| # | 項目 | 狀態 | 證據／落點 |
|---|---|---|---|
| 1 | Source/Trigger/Eval/Ticket/Mandate/Assignment 領域模型命名與對映 | 本次補 | 001；實體本體已存在（見下），缺的是統一命名 |
| 2 | 調度任務落盤、狀態機、lease/fencing、冪等、checkpoint、inbox/outbox | 已實作 | `internal/dispatch/{types,store,runner}.go`；審計複審 83 條歸零（`docs/dispatcher-audit.md`） |
| 3 | accepted chats gate、full_access 只認 turn target、群組只能發起不能批准 | 已實作 | `internal/pipeline/pipeline.go` `OnMessage`/`processSession`；審計 H4 |
| 4 | Admission table（actor×addressing×名單→explicit/inferred/ignore）窮舉表 | 已實作 | `internal/dispatch/authz.go` `EvaluateAdmission`/`AuthorizeScope`（窮舉測試 `TestAdmissionTableExhaustive`）；pipeline 分類 `internal/pipeline/dispatch_authz.go` `admissionForDispatch` 傳 `GuardDispatch`（002 §2） |
| 5 | Strength（explicit/inferred）寫入 Ticket/Mandate 並限制 inferred 權限上限 | 已實作 | Mandate.strength 落盤；inferred 不繼承 full_access、cursor 拒絕（`GuardDispatch` admission 分支＋`dispatchTaskTool` 窄化）；002 §2 |
| 6 | Policy 版本化（accept_mode 變更產生版本號） | 已實作 | `dispatch_policies` 版本列，`CurrentPolicy`/`SetPolicy`（`authz.go`）；chat_policies/settings 本身仍無版本（002 §3） |
| 7 | Mandate 不可變記錄（授權依據＋Policy 版本＋strength 落盤） | 已實作 | `dispatch_mandates`＋no-update/no-delete trigger，`CreateMandate`/`GetMandate`；派工建立後寫入，失敗取消任務回滾（002 §4） |
| 8 | Resume 前 revalidation、Policy 變更不立即撤銷進行中 Ticket | 已實作 | `RevalidateMandate`/`ResumeWithAdmission`；`task_resume` 以現行 admission 全驗，撤權/降級/off 擋下（002 §5） |
| 9 | Observe→auto（主動工作先記錄 would-accept 再開 auto） | 已實作 | Policy accept_mode off/observe/auto＋`GateAcceptance` 記 `dispatch_decisions`；巡檢（`ReservePatrol`）與 inferred 派工（routine/ambient/bot/巢狀）走 gate，explicit 不走（002 §6） |
| 10 | Worker slot 全域並發 2、硬夾制 8、depth≤2、預算護欄 | 已實作 | `internal/dispatch/guard.go` `GlobalConcurrency`/`ClampConcurrency`/`GuardDispatch` |
| 11 | 人的訊息保留槽（新背景工作不能擋人續作） | 已實作 | token 保留額 20%（`ForegroundReserveTokens`）＋slot 層 `CanClaimSlot`（claim 時非人工作至多 cap-1，cap=1 有 starvation guard）；003 §2 |
| 12 | Ack 上限 100 runes | 已實作 | `TruncateAck`/`AckMaxRunes`（`authz.go`），`PreRoute` ack 經截斷；003 §3 |
| 13 | Subscription fan-out（後續訊息自動投遞給 Ticket） | 已實作（窄版） | `dispatch_subscriptions`，派工建 subscription（owner=sender，sender=0 為 context-only）；`RouteFollowUp`＋pipeline `routeFollowUpMessage`：owner 回答 waiting 任務才消費投遞，context-only 只附上下文，running 任務不劫持（003 §4） |
| 14 | Follow-up ownership（後續訊息歸屬唯一）＋handback（超範圍交回重路由） | 已實作 | `RouteFollowUpFor`/`RouteFollowUp`（owner/context-only/handback/ignore）；handback 落回前台正常 admission，`ownedTask` 權限檢查不變（003 §5–6） |
| 15 | 長期記憶：版本鏈、現行規則注入、失效剔除、pinned、retrieval、提案制 | 已實作 | `internal/memory/`、`internal/letta/`、`internal/pipeline/memory_override_context.go`；CTRB override 0/13 |
| 16 | 任務上下文包 ≤6k tokens、段預算、elision、逃生門唯讀工具 | 已實作 | `internal/dispatch/contextpack.go` `AssembleContextPack`；審計 M3 |
| 17 | Taint-lite＋scoped grant（期限、綁 chat/task、可撤銷） | 已實作 | `internal/tools/taint.go`；審計 H1/H3/M18 |
| 18 | 付款 intent＋operator 私訊確認、signer 隔離、grant 例外明記 | 已實作 | ADR-0004/0005；審計 L4 記錄例外 |
| 19 | 不借無審批 shell：bash 風險分類、毀滅性擋下、sudo 逐次確認、敏感路徑封鎖 | 已實作 | `internal/tools/gateway.go` `ClassifyBash`、`internal/tools/sensitive.go`；005 |
| 20 | 後台調度總覽（唯讀任務/ledger/watchlist、cancel） | 已實作 | `internal/adminapi/dispatch.go`、`web/src/pages/Dispatch.tsx`；截圖待 operator 確認推版（既有待辦） |
| 21 | Attention panel（只列需要人的事）＋stage 表 | 已實作 | `internal/dispatch/attention.go` `StageOf`/`AssessAttention`/`SortAttention`；adminapi overview 帶 `stage`/`attention`/`stage_counts`（006） |
| 22 | 開關唯讀顯示、布林解析統一、flag 中途切換不需重啟 | 已實作 | `GET /api/settings` 的 `dispatch_settings`；審計 M16/M17；007 |
| 23 | Rejected concepts 逐項取捨帳本 | 本次補 | 008 |
| 24 | Docs 結構測試（編號文件/索引/術語/rejected 非空） | 本次補 | `docs_test.go（根目錄）` |
| 25 | Policy 切換 operator 入口（admin API＋後台＋版本歷史＋audit） | 已實作 | `GET/POST /api/dispatch/policy`（`internal/adminapi/dispatch.go`）、`web/src/pages/Dispatch.tsx` PolicySection、`ListPolicies`；同 mode 重切仍建新版本 |
| 26 | routine 本體走 GateAcceptance（timer/event/webhook/manual） | 已實作 | `gateRoutineRun`（`internal/pipeline/dispatch_authz.go`）接 `RunRoutine`；observe/off 記 decision 不執行、不停用 routine，one-shot 觸發被消耗不重排 |
| 27 | running/queued follow-up 明示 steer 自動投遞 | 已實作（窄版） | owner＋addressed＋明示標記（補充：/修正：/改成…/steer:）或回覆帶 task id 的助理訊息才消費；一般聊天/ambient/非 owner/handback 不劫持（003 §4） |
| 28 | 舊任務無 mandate 收斂 | 已實作 | standard/read_only 補建 inferred mandate（永不升級 explicit）；full_access/cursor legacy 不補建、僅 operator 私聊 explicit 可 resume；policy off 擋 legacy（002 §5） |

## 文件紀律

- 新術語先進 `GLOSSARY.md` 再進設計文件；同一概念全系統一個名字（001 的對映表是權威）。
- 設計文件寫「目標語意＋現況落點＋差異標記」；宣稱已實作必須指到檔案/符號/測試。
- 改授權、狀態機、開關預設時，同步改對應編號文件與本清單狀態；docs 測試守結構、不守語意，語意靠審計（比照 `docs/dispatcher-audit.md` 做法）。
