# 調度框架審計：實作 vs 設計文件

> 日期：2027-01-01。基準：`docs/dispatcher-design.md`（含頭部 Phase 1–3 取捨記錄）。實作：main `5d1a5bc`（審計前 fetch 確認本地＝遠端）。方法：設計拆 83 條可核查條目（跨切片重疊主題以最嚴判定計入缺口），逐條對程式碼證據（檔案:符號/測試名），數字型宣稱查常數與斷言；相關 go test 實跑全過。只審計，未改程式碼。

## 總判定

**不是完全符合。** 骨架（registry/四表+task_events、lease/fencing、狀態機、上下文包、提案制、守門、選擇性回報判準、heartbeat 零呼叫、taint 主幹、開關預設）與設計高度一致，頭部取捨記錄大體屬實；但有 7 條與設計不符、5 條未實作、51 條部分符合，含 4 個高嚴重度安全缺口與一條生產死碼鏈（stale/progress）。

## 條目統計（83 條）

| 判定 | 條數 |
|---|---|
| 完全符合 | 14 |
| 部分符合 | 51 |
| 未實作 | 5 |
| 與設計不符 | 7 |
| 設計後續修訂已記錄（核實屬實） | 6 |

完全符合代表：runAgent 複用、確定性預路由、elision/G5、記憶回寫提案制、衝突永不 supersede、四表欄位、cancel 語意、沉默/必報判準、前台只看 handoff 摘要、heartbeat 無事零呼叫、記憶提案鞏固、CTRB 96/94/95 可核實、開關預設值。
修訂已記錄代表：混合前台形狀、合併窗不延遲孤單完成、模糊判斷只剩巡檢異常類、DBOS 不引入（紙上評估，無原型對照）、提問直送 operator、judge/autoapprove/proactive 預設關。
未實作：前台瘦身 2–4k、歷史蒸餾、拆多 subagent 程式判準、全樹共享預算、§6.2 token 量測。

## 缺口清單（依嚴重度）

### 高

| # | 缺口 | 證據 | 成本 | 建議 |
|---|---|---|---|---|
| H1 | cursor 權限提升：guard 後強制 `brief.FullAccess=true`，非 full-access chat 可經 dispatch_task kind=cursor 取得 full-access Cursor 執行；且 tainted 前台可經此把私人資料寫進 brief 外送（非 taint sink） | `pipeline/dispatch.go:173`、`tools/taint.go` sink 清單 | 小 | 修：cursor 要求 parent FullAccess＋列入 taint sink，補測試 |
| H2 | subagent 空 allowlist＝全工具（§9 預設最小集未落地）；`run_subagent` 繼承 full_access，空清單等於 bash/browser/wallet 全開；指定 allowlist 時逃生門唯讀工具不保證在內；full_access subagent 可 tg_send 直發繞過前台 | `tools/gateway.go:toolAllowedByAllowlist`、`pipeline/subagent.go:spawnSubagent` | 中 | 修：派工填預設最小集、強制併入逃生門、subagent 層擋 tg_send_* |
| H3 | grant 綁定用 `ActiveChat`（每 account 一個 active run），並行下 taint/payment chat-grant 可綁錯 chat 甚至誤放行 | `pipeline.go:Service.active`、`RequestApproval` | 中 | 修：傳入呼叫端 tc.ChatID，廢除 ActiveChat 推斷 |
| H4 | 群組 full_access 未收緊：anyOperator 整批訊息（含 member）取得 fullAccess；task_status/cancel/steer 只驗 account，任一 accepted chat 成員可跨 chat 操作他人任務 | `pipeline.go:processSession`、`tools/dispatch.go:ownedTask` | 中 | 修：full_access 只認派工者身分；ownedTask 加 chat/sender 檢查 |

### 中

| # | 缺口 | 證據 | 成本 | 建議 |
|---|---|---|---|---|
| M1 | stale/steer-first 生產死碼＋progress 未接線：RenewLease 無條件刷新 updated_at，stale 條件永不成立；subagent 從不呼叫 Progress，progress_note 恆空。測試靠手動 backdate 掩蓋 | `dispatch/store.go:RenewLease`、`dispatch/heartbeat.go:HeartbeatScanAt`、`pipeline/dispatch.go:executeDispatchTask` | 小–中 | 修：RenewLease 不碰 updated_at 或加 progress_at；checkpoint 順手回報 progress；補真實續租整合測試 |
| M2 | 前台瘦身未做：受限前台仍完整 instruction＋全歷史，2–4k 目標無證據；§6.2 三階段皆無 token 對照量測；subagent 首 iter 總量（instruction+schema+pack）未量 | `pipeline.go:processSession` | 量測小/瘦身大 | 先修量測；瘦身延後，文件標目標未達 |
| M3 | 上下文包：各段預算未強制（只有總量 6000、runes/2 估算、never-trim 超量可破 6k）、pinned 記憶可被裁、selected_message_ids 無生產者且只查 Recent(30)、無 reply chain、parent plan 無生產者 | `dispatch/contextpack.go`、`pipeline/dispatch.go:assembleContextPack` | 中 | 修 selected 傳遞＋pinned 不裁＋段預算；蒸餾/parent plan 延後改文件 |
| M4 | delivered claim 先於送出：崩潰/送出失敗即遺失且 heartbeat 不補，實際 at-most-once，與 §5.3 at-least-once 相反；heartbeat 不掃 inbox、outbox 只計數不投遞 | `pipeline/dispatch_report.go:flushReportTasks`、`dispatch/heartbeat.go` | 中 | 修：送出成功後標記＋outbox 真重投，或 claim 帶 lease |
| M5 | 單件 handoff 不引用原訊息（最常見路徑）：合成訊息 ReplyToID 未被送出路徑使用，頭部宣稱對單件不成立 | `pipeline/dispatch.go:injectDispatchNotice`、`pipeline.go:runAgent` | 小 | 修：MsgID=0 時 fallback ReplyToID |
| M6 | 主動訊息上限拆桶：stale+queued 3、patrol 3、deadline 不限、digest 不限，合計可超 §8 每日 ≤3；cap 日期時區不一致 | `dispatch/heartbeat.go`、`pipeline/dispatch_proactive.go` | 小 | 修：統一會計或明文修訂設計為分桶 |
| M7 | watchlist interval <24h 被壓成每日一次；guard 失敗也消耗當日 slot/cap | `dispatch/proactive.go:RecordProactiveAction` | 小 | 修：record key 用 slot、移到 guard 通過後 |
| M8 | ask_person 非 dispatch 路徑（routine）仍阻塞輪詢最長 1800s；task_question 靠模型自律結束回合才 park | `tools/meta.go:askPersonSpec` | 中 | 修 routine park 形狀，或記錄為已知差異 |
| M9 | 事件欄位瘦身：dispatch 無簡報/pack/allowlist/deadline、progress token 為舊值、question 無 deadline、handoff 提案 ID 只拼文字、failure 無已完成 step、approval 無結構化動作 | `dispatch/types.go` envelope | 小 | 修 payload 補欄，或改文件承認事件只是通知 |
| M10 | steer/resume 語意：歷史 steer 重複 append、drain 先標 processed 崩潰遺失、簡報不更新版本、terminal 任務 steer 回成功；Resume 無任何入口、預算不可追加，budget-paused 實質死路 | `pipeline/dispatch.go`、`dispatch/store.go:Resume` | 中 | 修 steer 只 append pending；補 task_resume＋預算追加 |
| M11 | 派工冪等鍵：同訊息同 goal 合法平行/重派被吞、terminal 後不能重派、無鍵時不去重；TG 入口未落 inbox | `pipeline/dispatch.go:dispatchTaskTool` | 小 | 修：鍵加序號或僅非 terminal 去重 |
| M12 | fencing 漏洞：過期 running reclaim 可使並發達 3；CheckpointStep owner 檢查與 insert 非原子；SetContextPack/park 不帶 lease owner | `dispatch/store.go` | 小 | 修條件 insert＋owner 比對 |
| M13 | 預算：日預算預設 0=無限使 20% 保留額不生效；iter_budget 死欄位；cursor 不計 token；utility 不計 task；超標檢查在 iter 後 | `dispatch/guard.go`、`pipeline/dispatch.go:dailyBudgetRemaining` | 中 | 改文件明示需設定；iter_budget 實作或刪 |
| M14 | 決策層比設計窄：規則訊號只認明示背景語、routine/webhook 不走 dispatch、簡報完整性 OR 非 AND、並發 cap 可設定覆寫、拆多只有提示詞 | `dispatch/guard.go:PreRoute/GuardDispatch` | 小–中 | 多為刻意保守：改文件記錄現況與理由 |
| M15 | per-chat single-writer 未實作（預設 2 session、可設 10） | `pipeline/policy_sampling.go` | 中 | 修或接受改文件說明投遞串行化保證範圍 |
| M16 | flag 中途切換半開/半關：claim/heartbeat loop 不隨切換啟停、既有任務擱淺、工具面殘留、legacy 提案鞏固停擺 | `pipeline/dispatch.go:StartDispatcher` | 中 | 修：切換啟停 loop 或明示需重啟；flag 關仍允許既有任務收尾 |
| M17 | 開關後台不可見不可設定（只能改 DB）；布林解析三套；quiet 0,0 bug（想關深夜無效、測試深夜 flaky）；負值 cap=無上限巡檢 | `dispatch/report.go:quiet`、settings 白名單 | 小–中 | 修 bug 與夾制（小）；後台至少唯讀顯示 |
| M18 | scoped grant 無期限（schema 無 expires_at）；once token 只綁 account+pattern | `approval_grants` schema、`tools/taint.go` | 中 | 修加 expires_at；once 綁 chat/task |
| M19 | audit：前台 initiator 非 dispatch、taint/grant 無 task_id、後台 audit API 不回 task_id、直送通知無 audit | `tools/gateway.go`、`adminapi/handlers.go:audit` | 小 | 修補傳遞與 API 欄位 |
| M20 | bench 無 dispatch 工具、無 registry drain：CTRB 96/94/95 只證明 direct 不退化，不證明派工路徑；§11 量測語意未落 bench | `cmd/benchadapter` | 中 | 延後至統計版一併做；先改文件註明證明範圍 |
| M21 | 相關性/時效判準收窄未記錄：無活躍 chat 判斷；延後條件深夜 AND 不活躍 >6h（設計為 OR）；無 10 分鐘判準 | `dispatch/report.go:DecideReport` | 小 | 改文件記錄或修判準 |

### 低

| # | 缺口 | 成本 | 建議 |
|---|---|---|---|
| L1 | 狀態機額外轉移未記錄；同狀態轉移恆真使 terminal 可再轉移 | 小 | 修 CanTransition；額外轉移補進設計圖 |
| L2 | waiting wake_at 用自由文字 deadline；無 deadline 無限等；wallet_connect 付款不 park | 小 | deadline 解析失敗用預設 24h |
| L3 | 崩潰恢復 inbox 不重放，靠 heartbeat undelivered 兜底，與設計敘述不同 | 小 | 改文件記錄實際路徑 |
| L4 | 付款 grant 自動核准與「永遠私訊確認」字面衝突（既有分級審批，文件未記錄例外）；WC 付款無確認卡 | 小 | 接受改文件明記例外 |
| L5 | Cursor 續跑無測試、paused 後 resume 再 paused、transient retry 變 paused | 小 | 補 fake 測試＋強制重跑旗標 |
| L6 | digest 先 claim 日期遺失窗、與延後彙報重複；衝突提案件數進 digest 與頭部敘述不符 | 小 | 修或記錄 |
| L7 | 實作多出設計：admin watchlist API（無 UI/測試）、watch_manage、kind=cursor 統一入口、timeout/attempts/200k 上限等常數未記錄、deliver-notice 用 `{}` 非 envelope payload | 小 | 改文件補記；`{}` 修成合法 envelope |
| L8 | 文件債：architecture.md 無 Phase 3、README/tickets/GLOSSARY 未同步、無調度 ADR、設計頭部狀態行停在 988994e | 小 | 修文件 |

## 結論

設計骨架落地且取捨記錄可信，但「完全符合」不成立。優先序建議：先修高嚴重度四項（H1–H4，皆小–中成本）與 M1 死碼鏈，再處理投遞可靠性（M4/M5）與治理面（M16/M17）；其餘多數是「刻意保守但未記錄」——修文件即可，不必改行為。

---

## 修復後複審（2027-01-01）

使用者下令修補全部缺口。33 項逐項處置如下（修＝程式修至符合設計並附回歸測試；記錄＝設計文件明文記錄取捨/差異，判定改修訂已記錄）。複審方法：逐項對程式碼與新增測試證據核查（非獨立第三方審計，同一團隊複審）；`go vet ./...` 全過，`go test ./... -count=1` 除 3 個 flaky（`TestProgressTextAlongsideToolCalls`、`TestSemanticSteeringSteerVsQueue`、`TestBackgroundSubagentConcurrencyCapAndDelivery`，隔離重跑 3–5 次全過）外全過。CTRB formal 回歸因 xKiro 每日免費額度耗盡中斷（前 5 題全過後 429，direct 對照同樣 429，環境事故；見 benchmark `results/formal-auditfix/ANALYSIS.md`），額度重置後需以新 run-id 重跑，不宣稱回歸已通過。生產冒煙：server+benchadapter build、root 200、未登入 401、login/me/dashboard/accounts/settings/audit/approval-grants/watchlist 皆 200、diff secret 掃描乾淨。未部署。

### 複審判定統計（83 條）

| 判定 | 條數 |
|---|---|
| 完全符合 | 68 |
| 修訂已記錄（刻意取捨/已知差異，文件明文） | 15 |
| 部分符合 | 0 |
| 未實作 | 0 |
| 與設計不符 | 0 |

修訂已記錄 15 條含原 6 條，加上：M2 前台首 iter 總量未達 2–4k（instruction 已瘦身 698→368 估算 tokens，schema 3564＋全量 history 為大頭，文件明文未達）、M8 routine ask_person 阻塞保留、M14 規則訊號收窄與 routine/webhook 不走 dispatch、L4 付款 grant 自動核准例外與 WC 無確認卡、cursor/utility token 估算入帳、legacy subagent allowlist 收緊、taint grant 期限範圍、steer at-least-once 重播窗、digest 空內容同日重算。未實作五項處置：前台瘦身部分實作＋量測（目標未達已記錄）、歷史蒸餾實作（確定性蒸餾保留 id）、拆多程式判準實作、全樹共享預算實作、token 量測實作（bench path_measures）。

### 33 項逐項處置

| # | 處置 | 證據（測試/落點） |
|---|---|---|
| H1 | 修：cursor 派工要求 parent full-access 非 read-only，否則拒絕；brief 列 taint sink | `TestAuditH1CursorDispatchRequiresFullAccess`、`TestTaintDispatchCursorBriefIsSink` |
| H2 | 修：空 allowlist＝預設最小集、逃生門強制併入、背景直發 gateway 擋 | `TestAuditH2DefaultAllowlistPersistedAndLegacy`、`TestSubagentAllowlistDefaultAndEscapeHatch` |
| H3 | 修：grant 綁呼叫端 chat/sender/task，廢 ActiveChat | `TestAuditH3GrantBindingParallelChats`、`TestPaymentProposeThreadsChatAndTask` |
| H4 | 修：full_access 只認 turn target；ownedTask chat/sender 檢查 | `TestAuditH4GroupIdentityAndOwnership` |
| M1 | 修：progress_at 判 stale、裸續租不刷新、executor 真實回報 progress | `TestStaleRealRenewalSequence`（真實續租序列）、`TestAuditM1ProgressFromToolAndCheckpoint` |
| M2 | 修量測＋instruction 瘦身；總量目標未達記錄 | bench `path_measures`（fg 2124/subagent 2286/report 1960/heartbeat 0，bench 口徑）、`TestWiringForegroundInstructionSlim`（698→368，schema 3564） |
| M3 | 修：段預算/6k 硬上限/pinned 不丟/selected+reply by-id/蒸餾/parent plan | `TestContextPackSectionBudgetsAndHardCeiling`、`TestWiringContextPackSelectedMissingAndReplyChain`、`TestParentPlanDerivedAtCreate` |
| M4 | 修：送出成功才標記、outbox 真重投、inbox replay，at-least-once | `TestM4OutboxSweepRedeliversClaimedButUnsent` 等 3 測 |
| M5 | 修：MsgID=0 fallback ReplyToID | `TestAuditM5HandoffQuotesOrigin` |
| M6 | 修：統一每日會計桶、Taipei 日期 | `TestUnifiedProactiveCapAndPatrolSlots` |
| M7 | 修：slot key、Reserve/Commit/Release 兩段式 | 同上＋`TestWiringPatrolGuardFailureReleasesSlot` |
| M8 | 記錄：routine ask_person 阻塞保留，理由入設計文件 | `tools/meta.go` 註明＋設計文件 M8 節 |
| M9 | 修：payload v2 補齊設計欄位、v1 相容讀 | `TestEventPayloadFields` |
| M10 | 修：steer 不重複/不遺失/brief_version、terminal 回錯誤、task_resume＋預算追加 | `TestAuditM10SteerNotLostNotDuplicated`、`TestAuditM10ResumeBudgetAndForce` |
| M11 | 修：冪等鍵序號、terminal 可重派、TG 入口落 inbox 去重 | `TestAuditM11IdempotencyAndTGInbox` |
| M12 | 修：reclaim 計 cap、checkpoint 原子條件 insert、owned 寫入 fencing | `TestFencingReclaimCapAndOwnedWrites` |
| M13 | 修：iter_budget＋pre-iter 檢查、全樹/日帳 ledger、保留額安全預設、分類入帳（估算記錄） | `TestBudgetsIterLedgerTreeReserve`、`TestWiringPreIterBudgetPauses` |
| M14 | 修 AND/拆多判準/並發硬夾制；規則收窄與 routine 路由記錄 | `TestSplitCriterionAndConcurrencyClamp`＋設計文件 M14 節 |
| M15 | 修：同 chat 前台預設串行（cap 1，opt-in 放寬） | `TestM15PerChatSingleWriterDefault` |
| M16 | 修：flag 切換不需重啟、關閉降投遞收尾、claim loop idempotent | `TestM16FlagOffHeartbeatStillDeliversExisting` |
| M17 | 修：後台唯讀 dispatch_settings、布林統一、quiet 0,0 可關、負 cap 夾制 | `TestDispatchSettingsReadOnlyView`、`TestQuietDisableBoolAndCapClamp` |
| M18 | 修：grant expires_at（taint chat 30d/account 90d）、once 綁 chat/task | `TestAuditM18GrantExpiry` |
| M19 | 修：initiator/task_id audit、admin API 欄位、direct_notice audit | `TestDispatchAuditInitiatorAndTaskID` |
| M20 | 修：BENCH_DISPATCH 派工模式＋drain＋量測，預設不變 | `TestBenchDispatchModeDrainsAndMeasures`、`TestBenchDefaultModeUnchangedFields` |
| M21 | 修：活躍 chat/10 分鐘時效/延後 OR | `TestDecideReportRelevanceFreshness`、`TestWiringReportContextQuietAndActive` |
| L1 | 修：狀態機嚴格化，保留額外轉移入文件 | `TestStateMachineStrict` |
| L2 | 修：waiting 預設 24h wake_at | `TestWaitingDeadlineDefault` |
| L3 | 修＋記錄：inbox/outbox 重放路徑落地，實際路徑入文件 | M4 測試＋設計文件 L3 節 |
| L4 | 記錄：grant 自動核准例外、WC 簽署即確認 | 設計文件 L4 節 |
| L5 | 修：cursor 續跑 fake 測試、resume/force/transient 語意 | `TestAuditL5CursorResumeFake` |
| L6 | 修：digest claim lease、去重、衝突件數進 digest | `TestDigestClaimLeaseAndDedupe`、`TestWiringDigestInputConflictAndAlreadyReported` |
| L7 | 修 envelope＋記錄多出設計與常數清單 | `TestBarePayloadsBecomeEnvelopes`＋設計文件 L7 節 |
| L8 | 修：architecture/README/tickets/GLOSSARY/ADR 0006/設計頭部同步 | 文件 diff |

### 剩餘差異（皆已文件記錄）

前台首 iter 總量未達 2–4k 目標（schema＋history 大頭）；routine ask_person 阻塞；規則層只認明示背景語、routine/webhook 不走 dispatch；付款 grant 自動核准例外；cursor/utility token 估算口徑；CTRB formal 回歸待額度重置重跑（環境阻擋，非機制）；裝置節點 delegate 與統計版 CTRB 維持原定未做；未真實部署驗證（巡檢體感、taint 攔截頻率、合併窗體感待灰度）。
