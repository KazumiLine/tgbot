# 008 Rejected concepts

> 取捨帳本：逐項講為什麼不要某概念。改設計想引入下列任一項時，先在本文件寫推翻理由（新證據/新約束），再動工。來源標記：dsh＝dsh-superagent 對照、框架＝`docs/dispatcher-design.md` §1 研究、定案＝operator grill 定案/ADR。

| # | 概念 | 來源 | 拒絕理由 | 改用什麼 |
|---|---|---|---|---|
| 1 | worker 無審批 shell 當預設 | dsh | tgbot 有付款/錢包/私人資料，執行層閘門必須比 dsh 嚴；dsh 自己明言那不是安全邊界 | bash 風險分類＋sudo 確認＋allowlist 最小集（005） |
| 2 | 單 repo 假設／GitHub 為唯一 Source | dsh | 產品是 TG 真人帳號助理，工作面是 chat 不是 repo | Source 多型：TG/排程/巡檢/webhook（001） |
| 3 | 跨 Source 身分靠 prompt 文字 | dsh | people 身分記憶已更完整且可查 | people 表身分卡（004 §5） |
| 4 | 為了像 dsh 弱化記憶紀律 | dsh | 版本鏈＋elision 是量化強項（override 0/13） | 正式建模保留（004） |
| 5 | handoff 交棒（subagent 直接對使用者） | 框架 | 人格分裂、回報不可選擇性、授權擴散 | agents-as-tools＋handoff 事件回前台（000 原則 1） |
| 6 | subagent 吃全歷史 | 框架 | 免費額度成本＋compaction 互相干擾 | 任務上下文包 ≤6k（004 §3） |
| 7 | 多 agent 群聊廣播（AutoGen 形狀） | 框架 | 成本二次成長、歸屬不清；AutoGen 已 archive | 前台調度＋ownership 單歸屬（003 §5） |
| 8 | deterministic replay（Temporal/Restate/DBOS 引擎） | 框架 | LLM loop 非確定，replay 紀律是淨負擔；DBOS SQLite 實證薄＋schema 耦合（Phase 2 已評估不引入） | 顯式狀態機＋step checkpoint＋lease/fencing（001/003） |
| 9 | 多服務/多 container 部署 | 框架 | 單操作者單機，維運成本不抵收益 | 單 binary＋SQLite（ADR-0002、007） |
| 10 | 完整 taint 追蹤引擎 | 框架 | 成本高、誤攔癱瘓正常外送 | taint-lite：source/sink 清單＋scoped grant（005 §3） |
| 11 | Auto 代答審批（OpenBot 形狀） | 定案 | operator 定案 Manual，付款/審批不自動代答 | 私訊確認＋grant 分級（002 §7） |
| 12 | Bot API／冒充真人隱匿身分 | 定案 | 專用真人帳號＋bio 標明 AI 是身分界線 | MTProto＋自然語氣/多泡泡（ADR-0001） |
| 13 | 多租戶 | 定案 | 單一操作者產品形狀 | 單帳密後台、多 Agent 帳號（001） |
| 14 | routine/webhook 立即全進 dispatch registry | 審計 M14 | 現況 scheduler 路徑穩定；全遷移風險大、收益未證 | 刻意保守記錄；目標形狀在 001，遷移另開任務評估 |
| 15 | 固定頻率模型喚醒 heartbeat（如每 60 分鐘打模型） | 框架 | 免費額度燒不起；無事應零成本 | 30s 純 DB tick＋事件驅動（003） |
| 16 | 拆多 subagent 當預設／平行越多越好 | 框架 | 多 agent 約 15× token（Anthropic 公開實證量級） | 預設單派；獨立＋可平行＋>10 tool calls 才拆（`ShouldSplitSubagents`） |
| 17 | shell 5 秒轉背景、背景 30 分鐘上限照抄數字 | dsh | 數字綁 dsh 的 coding 場景；tgbot 任務型態不同 | 任務背景化＋timeout 分層（003 §1） |
| 18 | speculative execution／Watchdog（dsh 文章設計） | dsh | prototype 未實作、無實證；投機執行燒免費額度 | stale steer-first＋heartbeat（003） |
| 19 | 記憶全自動寫入 approved（CrewAI 形狀） | 框架 | 並行寫入 last-write-wins 重演 override 事故 | 提案制＋鞏固佇列（004 §4） |
| 20 | 裝置節點 delegate（Phase 3 原定） | 設計 | 無需求證據前不做；多節點會動搖唯一寫入者與 lease 語意 | 有需求再評估，屆時先改 001 §4 |

## 借用清單（與拒絕相對照）

借 dsh：admission table＋strength、Policy 版本＋Mandate＋resume revalidation、observe→auto、Subscription fan-out＋ownership＋handback、attention panel＋stage、人的保留槽、ack 上限、編號文件＋術語表＋本帳本＋docs 測試。狀態（已實作/本次補/延後）以 README 差異清單為準，不在本文件重複宣稱。
