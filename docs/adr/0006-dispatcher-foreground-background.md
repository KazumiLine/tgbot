# 調度框架：前台保持控制權、背景任務落盤、成本紀律優先

長任務不能卡前台、重啟不能遺失、免費模型額度不能被全歷史與固定稅吃掉，故採
agents-as-tools 形狀：前台調度 agent 永遠面對使用者，subagent 只吃程式組裝的
任務上下文包（≤6k tokens）、結果以 handoff 摘要回前台；任務狀態以 SQLite
registry（四表＋task_events、lease/fencing、step checkpoint）為唯一真相，
投遞 at-least-once（送出成功後標記、heartbeat 重投 outbox/inbox）。
判斷便宜優先：確定性預路由與回報判準打底，模型判斷合併進既有呼叫，不疊固定稅；
heartbeat 無事零模型呼叫。主動巡檢/digest/judge/autoapprove 預設關，taint-lite
預設開；`dispatcher_enabled=0` 可切回同步路徑。不引入 durable execution 框架
（DBOS 評估後不採用：deterministic replay 與 LLM 非確定 loop 不合）。
細節與取捨見 `docs/dispatcher-design.md`，審計見 `docs/dispatcher-audit.md`。
