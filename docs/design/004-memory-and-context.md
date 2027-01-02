# 004 記憶與上下文

> tgbot 的已量化強項（CTRB override 0/13），本文件把既有機制正式建模，不改行為。dsh 無長期記憶系統，這塊不借、不弱化（000 原則 6、008）。

## 1. 分層模型

| 層 | 內容 | 落點 | 注入方式 |
|---|---|---|---|
| 現行規則 | 已核准記憶中的 hard/explicit/guide 規則，含生效時間 | `internal/memory/versions.go`、`internal/pipeline/memory_override_context.go`、rule scope 分類 `internal/pipeline/rule_scope.go`（G5 動態注入） | 每回合現行規則區塊（≤6000 runes），格式區規則僅 generate 類回合帶 |
| Core blocks | Letta 式常駐區塊（persona/human 等）＋版本鏈 | `internal/letta/`、`internal/tools/letta.go` | 穩定前綴常駐 |
| Pinned | pinned 記憶＋pinned_state digest（任務/狀態釘選） | `internal/pipeline/pinned_state_test.go` 對應實作、memories.pinned | 永遠帶 digest，上下文包裁剪不丟條目 |
| Recall | 原始歷史（messages）＋摘要 | `internal/memory/memory.go` `Record/Recent/GetSummary` | 近期窗＋摘要；失效 span 物理剔除（elision）後才進上下文 |
| Archival/retrieval | 語意檢索 top-k（embedding＋CJK 2-gram 混合，3s timeout 退關鍵字） | `internal/memory/retrieve.go`、`embed.go`、`retrieval_store.go`（`memory_vectors`） | retrieval 模式尾段注入（預設 top 6/1200 runes）；legacy 模式注入全部可見 approved |
| People | 身分卡：role/trust、public/private notes | `internal/memory/people.go` | 發話者身分卡；private_notes 僅 operator 任務且是 taint source（005） |

模式開關：settings `memory_retrieval_mode` 預設 `legacy`；`retrieval` 時穩定前綴只放核心記憶、相關記憶放易變尾段保 prompt cache 前綴（細節 `docs/architecture.md` 行為節）。

## 2. 版本鏈與失效（override 防護）

- 記憶變更走 supersede：新值 approved 後舊值標 `superseded`＋`superseded_by`＋`valid_from`，不刪除（`internal/memory/versions.go`）。
- 歷史原文進上下文前過 elision：被 supersede 的 span 物理剔除，模型看不到舊值原文、只看到現行規則區塊的現行值。這是 override 0/13 的機制本體，前台與 subagent 路徑共用同一 elider（`newHistoryElider`，`internal/pipeline/dispatch.go` `assembleContextPack`），不另開後門。
- 記憶以 context 資料層注入、非 system 指令；三層指令（全域＞persona＞聊天室規則）不能被記憶內容擴大權限。

## 3. 任務上下文包（subagent 的唯一通道）

Subagent 不吃全歷史，吃程式組裝的自包含包（`internal/dispatch/contextpack.go` `AssembleContextPack`，總量硬上限 `PackBudgetTokens=6000`，runes/2 估算）：

```
[任務簡報]      goal＋done_criteria＋output_format（三必填，GuardDispatch AND 檢查）
[現行規則切片]  hard 全帶＋explicit/guide 依 scope 過濾
[相關記憶]      retrieval top-k＋pinned，每條帶生效時間與來源 ID
[近期歷史窗]    selected_message_ids 命中原文（elision 後）＋最近 N 則＋reply chain
[任務狀態]      pinned_state digest＋parent plan（由 parent 列衍生）
[身分與權限]    發話者身分卡、allowlist、full_access/read_only、預算
[回報契約]      handoff 格式、提問方式（task_question park）
```

- 段預算強制＋總量 6k 硬上限、never-trim 段超量截字註記、pinned 不丟條目、歷史超預算確定性蒸餾保留 message id（零模型呼叫，`DistillHistory`；審計 M3）。
- 裁剪留痕；subagent 有唯讀逃生門（`memory_search`/`history_search` 強制併入 allowlist，審計 H2），需要時查回比預塞便宜。
- 包在 executor 模型 run 前組裝並落盤（`context_pack_json`），崩潰恢復重用不重組；派工 ack 只做 create+claim（003 ack 紀律）。
- 前台上下文不同形狀：現行規則＋近期窗＋**進行中任務清單**（registry 確定性查詢，回答「做到哪了」不靠模型回憶）＋未投遞結果摘要。instruction 已瘦身（698→368 估算 tokens），但 schema（3564）＋全量 history 使首 iter 總量未達 2–4k 目標——明文未達，不宣稱達標（審計 M2，bench 口徑量測見 `cmd/benchadapter` path_measures）。

## 4. 回寫：提案制

- Subagent/自動學習的記憶寫入一律 pending 提案＋來源 task_id；sleep-time 鞏固（`ConsolidateMemoryProposals`：去重、與 approved 相似 ≥0.6 bigram 判衝突留 operator、replaces_id 強制剝除）或 operator 核准後生效。`dispatch_proposal_autoapprove=1` 才自動核准無衝突提案（預設關，002 §6 observe→auto 適用對象）。
- Subagent 提案**永不 supersede operator 核准值**（`ApproveMemory` 護欄），只能並列待審。operator 明說「記住 X」直接生效且為核心記憶。
- 跨 subagent 共享只經三個確定性通道：registry 任務狀態、pinned_state、已核准記憶。不共享對話、不共享未核准提案；sibling 結果要共享由 parent 寫進簡報。
- 群組任務不寫長期記憶（投毒防護）；ignore 的 Trigger 不落記憶（002）。

## 5. 跨 Source 身分

身分靠 people 記錄（TG user id 為鍵、role/trust/notes），不靠 prompt 文字描述（與 dsh 的取捨差異，008）。同一人在不同 chat 的身分卡一致；private_notes 只在 operator 任務注入且觸發 taint（005）。多帳號時記憶 per account 隔離（每帳號獨立 session/persona/記憶，`docs/architecture.md`）。
