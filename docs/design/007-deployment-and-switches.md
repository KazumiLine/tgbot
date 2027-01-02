# 007 部署與開關

## 1. 部署形狀（已實作）

- 單一 Go binary：React+Vite 後台 embed、SQLite 儲存、MTProto 真人帳號、直接操作部署主機（一般使用者權限）。入口 `cmd/server`（設定、主金鑰、supervisor/scheduler/http 啟動）。
- 後台預設綁本機、固定帳號 admin、首次啟動密碼存專案 `data/admin-credentials.txt`；對外存取方式由 operator 決定（現況 debug 版部署於 operator 伺服器、proxy 8880，release 版未編譯、真實帳號未驗——狀態以 `docs/architecture.md` 與記憶為準，本文件不宣稱生產就緒）。
- 模型 BYOK 多廠商 profile（OpenAI 相容/Anthropic/Gemini/Ollama，eino 隔離，ADR-0003）；現況主力 free-relay 免費額度，成本紀律見 000 原則 5。
- 升級/回滾：schema migration 在啟動時冪等執行（`internal/store`、`Registry.EnsureSchema` 加欄不刪欄）；`dispatcher_enabled=0` 切回同步路徑無需 schema 回滾（舊表保留、既有任務投遞收尾）。

## 2. 開關表（權威清單）

布林解析統一 `dispatch.ParseBoolSetting`：`1/true/yes/on`＝開、`0/false/no/off`＝關、空/無效回預設（打錯字不翻安全開關，審計 M17）。唯讀檢視 `GET /api/settings` → `dispatch_settings`（raw/effective/default）；改值寫 settings 表。

| 開關 | 預設 | 生效 | 說明 |
|---|---|---|---|
| `dispatcher_enabled` | 開 | 即時（不需重啟） | 關＝heartbeat 降為投遞收尾（due reports/outbox/inbox 重投照跑）、新派工拒絕並說明原因、claim loop 停（審計 M16） |
| `dispatch_heartbeat_seconds` | 30 | 改間隔需重啟；0＝關 tick | heartbeat 純 DB 掃描週期（003/008：無事零模型呼叫） |
| `dispatch_merge_window_seconds` | 60 | 即時 | 回報合併窗；0＝立即；孤單完成不延遲（003 §3） |
| `dispatch_quiet_start`/`dispatch_quiet_end` | 0 / 7 | 即時 | 深夜延後窗（`dispatch_report_timezone`，預設 Asia/Taipei）；明確 0,0＝停用深夜 |
| `dispatch_digest_hour` | 8 | 即時 | 晨間 digest 小時；空內容沉默 |
| `dispatch_report_judge` | 關 | 即時 | 巡檢異常模糊類合併一次 utility 判斷 |
| `dispatch_proposal_autoapprove` | 關 | 即時 | 無衝突記憶提案 sleep-time 自動核准（004 §4） |
| `dispatch_proactive_enabled` | 關 | 即時 | watchlist 巡檢＋digest 主開關；目標 observe→auto（002 §6，延後） |
| `dispatch_proactive_daily_cap` | 3 | 即時 | 主動通知每日上限（統一會計桶）；負值夾 0 |
| `dispatch_patrol_token_budget` | 20000 | 即時 | 單次巡檢 token 預算 |
| `dispatch_stale_steer_first` | 開 | 即時 | stale 先 steer subagent、再一窗未進度才通知 operator；關＝立即通知 |
| `taint_lite_enabled` | 開 | 即時 | 安全機制預設開（005 §3）；關閉需明示 |
| `memory_retrieval_mode` | `legacy` | 即時 | `retrieval`＝核心常駐＋top-k 尾段（004 §1） |
| per-account `daily_token_budget` | 0（未設定） | 即時 | 守門以安全預設 500k 推導背景可用量並保留前台 20%（`DefaultDailyTokenBudget`，審計 M13）；設定後以設定值為準 |

## 3. 開關紀律

- 主動吵人的預設關、安全機制預設開（000 原則 8）；新開關進本表＋`dispatchSettingsView` 唯讀顯示，否則不算完成（審計 M17 教訓：開關後台不可見）。
- 開關切換不得讓既有任務擱淺：關 dispatcher 時既有 Ticket 完成投遞才停（審計 M16）；關 proactive 不取消已派巡檢 Ticket。
- 數值開關一律夾制（並發 ≤8、cap 負值夾 0、預算上限），不接受「0＝無上限」語意，除非本表明記。
