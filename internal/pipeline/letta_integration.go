package pipeline

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"tgagent/internal/agent"
	"tgagent/internal/letta"
	"tgagent/internal/memory"
)

// ensureLetta lazily initializes Letta stores when Store is available.
func (s *Service) ensureLetta() {
	if s == nil || s.Store == nil {
		return
	}
	s.lettaOnce.Do(func() {
		if s.LettaBlocks == nil {
			if bs, err := letta.NewBlockStore(s.Store); err == nil {
				s.LettaBlocks = bs
				_ = bs.MigrateAllAccounts()
			}
		}
		if s.LettaSources == nil {
			if ss, err := letta.NewSourceStore(s.Store); err == nil {
				s.LettaSources = ss
			}
		}
		if s.LettaToolRules == nil {
			if trs, err := letta.NewToolRuleStore(s.Store); err == nil {
				s.LettaToolRules = trs
			}
		}
		if s.LettaSleepTime == nil {
			if sts, err := letta.NewSleepTimeStore(s.Store); err == nil {
				s.LettaSleepTime = sts
			}
		}
	})
}

// lettaScopesFor builds the shared memory block scopes for a chat turn (or subagent).
func lettaScopesFor(accountID string, chatID int64, subagentRunID string) []letta.ScopeRef {
	var scopes []letta.ScopeRef
	if accountID != "" && chatID != 0 {
		scopes = append(scopes, letta.ScopeRef{Type: "chat", ID: fmt.Sprintf("%s:%d", accountID, chatID)})
	}
	if subagentRunID != "" {
		scopes = append(scopes, letta.ScopeRef{Type: "subagent", ID: subagentRunID})
	}
	if accountID != "" {
		scopes = append(scopes, letta.ScopeRef{Type: "account", ID: accountID})
	}
	scopes = append(scopes, letta.ScopeRef{Type: "global", ID: "default"})
	return scopes
}

// lettaBlocksSplit fetches all core memory blocks mounted for (account, chat, optional subagent)
// and splits them into read-only (stable prefix) and mutable (volatile tail).
func (s *Service) lettaBlocksSplit(acct *Account, chatID int64, subagentRunID ...string) (readOnly, mutable []letta.Block) {
	s.ensureLetta()
	if s.LettaBlocks == nil || !s.LettaBlocks.Enabled() || acct == nil {
		return nil, nil
	}
	_, _ = s.LettaBlocks.EnsurePersonaBlock(acct.ID, acct.Persona)
	subID := ""
	if len(subagentRunID) > 0 {
		subID = strings.TrimSpace(subagentRunID[0])
	}
	blocks, err := s.LettaBlocks.ListForScopes(lettaScopesFor(acct.ID, chatID, subID))
	if err != nil || len(blocks) == 0 {
		return nil, nil
	}
	return letta.SplitBlocksByReadOnly(blocks)
}

func defaultChatScope(chatType string, chatID int64) string {
	if chatType == "private" || (chatType == "" && chatID > 0) {
		return "private"
	}
	return "group"
}

func resolveSleepTimeScope(requested, chatType string, chatID int64, hasOperator bool) string {
	def := defaultChatScope(chatType, chatID)
	switch strings.ToLower(strings.TrimSpace(requested)) {
	case "private", "group":
		return strings.ToLower(strings.TrimSpace(requested))
	case "global":
		if hasOperator || chatID == 0 {
			return "global"
		}
		return def
	default:
		return def
	}
}

// recordSleepTimeTurn records a completed chat turn and asynchronously launches
// the sleep-time consolidation agent whenever the configured turn frequency is met (Q5 B).
func (s *Service) recordSleepTimeTurn(acct *Account, chatID int64, chatType string) {
	s.ensureLetta()
	if s.LettaSleepTime == nil || acct == nil || chatID == 0 {
		return
	}
	due, _ := s.LettaSleepTime.RecordTurn(acct.ID, chatID)
	if !due {
		return
	}
	go func() {
		lctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.RunSleepTimeConsolidation(lctx, acct, chatID, chatType); err != nil && s.Store != nil {
			s.Store.LogChat("warn", acct.ID, chatID, "sleeptime consolidation failed: "+err.Error())
		}
	}()
}

// RunSleepTimeLoop periodically checks for idle chats with unconsolidated turns
// and runs the background sleep-time memory consolidation agent (Q5 B).
func (s *Service) RunSleepTimeLoop(ctx context.Context) {
	s.ensureLetta()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.LettaSleepTime == nil {
				continue
			}
			due, err := s.LettaSleepTime.DueIdleChats(time.Now())
			if err != nil || len(due) == 0 {
				continue
			}
			for _, st := range due {
				acct, err := s.LoadAccount(st.AccountID)
				if err != nil || acct == nil || !acct.Enabled {
					continue
				}
				chatType := "group"
				if st.ChatID > 0 {
					chatType = "private"
				}
				lctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				if rerr := s.RunSleepTimeConsolidation(lctx, acct, st.ChatID, chatType); rerr != nil && s.Store != nil {
					s.Store.LogChat("warn", acct.ID, st.ChatID, "sleeptime idle consolidation failed: "+rerr.Error())
				}
				cancel()
			}
		}
	}
}

// RunSleepTimeConsolidation runs one background sleep-time memory consolidation
// pass for (acct, chatID): reads unconsolidated messages, dedupes/rethinks core
// memory blocks, inserts archival memories directly (no approval), and updates
// public person notes/properties.
// preEvictionMemorySave runs a memory-pressure consolidation pass on messages
// about to be evicted from cross-turn history so important facts are saved
// to core/archival memory before sliding-window summarization.
func (s *Service) preEvictionMemorySave(ctx context.Context, acct *Account, chatID int64, chatType string, toEvict []memory.Entry) {
	s.ensureLetta()
	if s.Memory == nil || acct == nil || chatID == 0 || len(toEvict) == 0 {
		return
	}
	// Deterministic pinning first, on the full eviction set: the LLM
	// consolidation below may be skipped (already consolidated) or may
	// paraphrase away exact task/document state, and the rolling
	// summary is not guaranteed to keep it either.
	s.pinEvictedState(acct, chatID, toEvict)
	var pending []memory.Entry
	var lastConsolidated int64
	if s.LettaSleepTime != nil {
		lastConsolidated = s.LettaSleepTime.GetState(acct.ID, chatID).LastMsgID
	}
	for _, e := range toEvict {
		if e.ID > lastConsolidated {
			pending = append(pending, e)
		}
	}
	if len(pending) == 0 {
		return
	}
	lastID := pending[len(pending)-1].ID
	edits, err := s.consolidateEntries(ctx, acct, chatID, chatType, pending, "preevict",
		"【記憶壓力提醒】以下對話即將被壓縮移出視窗，請先將其中具長期價值的事實、規則、決定或偏好存入 Core Memory 或 Archival Memory。")
	if err != nil {
		if s.Store != nil {
			s.Store.LogChat("warn", acct.ID, chatID, "pre-eviction memory save skipped: "+err.Error())
		}
		return
	}
	if s.LettaSleepTime != nil {
		_ = s.LettaSleepTime.RecordRunResult(acct.ID, chatID, lastID, edits, nil, true)
	}
	if s.Store != nil {
		s.Store.LogChat("info", acct.ID, chatID, fmt.Sprintf("pre-eviction memory save completed (%d edits)", edits))
	}
}

// preEvictionSaveMessages runs a memory-pressure save pass on in-turn agent
// messages about to be evicted after a single-jump over ContextWindow.
func (s *Service) preEvictionSaveMessages(ctx context.Context, acct *Account, chatID int64, chatType string, msgs []*agent.Message) {
	s.ensureLetta()
	if s.Memory == nil || acct == nil || chatID == 0 || len(msgs) == 0 {
		return
	}
	var entries []memory.Entry
	for _, m := range msgs {
		if m == nil || strings.TrimSpace(m.Content) == "" {
			continue
		}
		entries = append(entries, memory.Entry{
			Role:    string(m.Role),
			Sender:  string(m.Role),
			Content: m.Content,
		})
	}
	if len(entries) == 0 {
		return
	}
	s.pinEvictedState(acct, chatID, entries)
	edits, err := s.consolidateEntries(ctx, acct, chatID, chatType, entries, "preevict",
		"【記憶壓力提醒】本輪對話脈絡已達上限，以下訊息即將被壓縮移出視窗，請先將重要事實存入記憶。")
	if err != nil {
		if s.Store != nil {
			s.Store.LogChat("warn", acct.ID, chatID, "in-turn pre-eviction save failed: "+err.Error())
		}
		return
	}
	if s.Store != nil {
		s.Store.LogChat("info", acct.ID, chatID, fmt.Sprintf("in-turn pre-eviction memory save completed (%d edits)", edits))
	}
}

func (s *Service) RunSleepTimeConsolidation(ctx context.Context, acct *Account, chatID int64, chatType string) error {
	s.ensureLetta()
	if s.LettaSleepTime == nil || s.Memory == nil || acct == nil || chatID == 0 {
		return nil
	}
	state := s.LettaSleepTime.GetState(acct.ID, chatID)
	entries, err := s.Memory.After(acct.ID, chatID, state.LastMsgID)
	if err != nil {
		_ = s.LettaSleepTime.RecordRunResult(acct.ID, chatID, state.LastMsgID, 0, err, false)
		return err
	}
	if len(entries) == 0 {
		_ = s.LettaSleepTime.RecordRunResult(acct.ID, chatID, state.LastMsgID, 0, nil, true)
		if s.Store != nil {
			s.Store.LogChat("info", acct.ID, chatID, "sleeptime consolidation noop (no new messages)")
		}
		return nil
	}
	lastID := entries[len(entries)-1].ID
	edits, cerr := s.consolidateEntries(ctx, acct, chatID, chatType, entries, "sleeptime", "")
	if cerr != nil {
		advance := strings.Contains(cerr.Error(), "parse consolidation plan")
		_ = s.LettaSleepTime.RecordRunResult(acct.ID, chatID, lastID, 0, cerr, advance)
		if s.Store != nil {
			s.Store.LogChat("warn", acct.ID, chatID, "sleeptime consolidation error: "+cerr.Error())
		}
		return cerr
	}
	if s.Store != nil {
		s.Store.LogChat("info", acct.ID, chatID, fmt.Sprintf("sleeptime consolidated %d memory edits", edits))
	}
	return s.LettaSleepTime.RecordRunResult(acct.ID, chatID, lastID, edits, nil, true)
}

func (s *Service) consolidateEntries(ctx context.Context, acct *Account, chatID int64, chatType string, entries []memory.Entry, editedBy, extraNote string) (int, error) {
	// Build compact input for sleep-time agent.
	var sb strings.Builder
	scopes := lettaScopesFor(acct.ID, chatID, "")
	if s.LettaBlocks != nil {
		if blocks, berr := s.LettaBlocks.ListForScopes(scopes); berr == nil && len(blocks) > 0 {
			sb.WriteString("【目前 Core Memory Blocks】\n")
			sb.WriteString(letta.CompileBlocks(blocks, false))
			sb.WriteString("\n\n")
		}
	}
	if strings.TrimSpace(extraNote) != "" {
		sb.WriteString(extraNote + "\n\n")
	}
	sb.WriteString("【近期尚未整理的對話】\n")
	if len(entries) > 60 {
		entries = entries[len(entries)-60:]
	}
	for _, e := range entries {
		who := e.Sender
		if e.Role == "assistant" {
			who = "assistant"
		}
		fmt.Fprintf(&sb, "[%s sender_id=%d] %s\n", who, e.SenderID, truncateRunes(e.Content, 400))
	}
	// Include similar existing archival memories so the sleep-time agent can dedupe/supersede.
	lastText := entries[len(entries)-1].Content
	if existing := s.Memory.SimilarForLearning(ctx, acct.ID, chatID, chatType, lastText, 8); len(existing) > 0 {
		sb.WriteString("\n【既有相似歸檔記憶（供去重或 supersedes）】\n")
		for _, m := range existing {
			fmt.Fprintf(&sb, "- id=%s scope=%s: %s\n", m.ID, m.Scope, m.Content)
		}
	}
	raw, err := s.generateUtility(ctx, acct, letta.SleepTimeSystemPrompt, sb.String())
	if err != nil {
		return 0, err
	}
	plan, err := letta.ParseConsolidationPlan(raw)
	if err != nil {
		return 0, fmt.Errorf("parse consolidation plan: %w", err)
	}
	hasOperator := chatType == "private"
	if !hasOperator && acct.OperatorUserID != 0 {
		for _, e := range entries {
			if e.SenderID == acct.OperatorUserID {
				hasOperator = true
				break
			}
		}
	}
	edits := 0
	if s.LettaBlocks != nil {
		for _, be := range plan.BlockEdits {
			label := strings.TrimSpace(be.Label)
			if label == "" {
				continue
			}
			var updated *letta.Block
			var berr error
			switch strings.ToLower(strings.TrimSpace(be.Op)) {
			case "append":
				updated, berr = s.LettaBlocks.AppendInScopes(scopes, label, be.Content, editedBy)
			case "replace":
				updated, berr = s.LettaBlocks.ReplaceInScopes(scopes, label, be.OldContent, be.NewContent, editedBy)
			case "rethink":
				updated, berr = s.LettaBlocks.RethinkInScopes(scopes, label, be.Content, editedBy)
			}
			if berr == nil && updated != nil {
				edits++
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acct.ID,
					ChatID:    chatID,
					BlockID:   updated.ID,
					Label:     updated.Label,
					Op:        editedBy + "_" + be.Op,
					Summary:   be.Content + be.NewContent,
					EditedBy:  editedBy,
				})
			}
		}
	}
	for _, ai := range plan.ArchivalInserts {
		content := strings.TrimSpace(ai.Content)
		if content == "" {
			continue
		}
		scope := resolveSleepTimeScope(ai.Scope, chatType, chatID, hasOperator)
		sup := strings.TrimSpace(ai.Supersedes)
		if sup != "" {
			if _, ok := s.Memory.ValidReplaceTarget(acct.ID, sup, chatID, chatType); !ok {
				if s.Store != nil {
					s.Store.LogChat("warn", acct.ID, chatID, fmt.Sprintf("%s ignored out-of-scope supersede target %s", editedBy, sup))
				}
				sup = ""
			}
		}
		if sup != "" {
			s.Memory.RecordMemoryVersionByID(sup, "before_"+editedBy+"_supersede", editedBy)
			if lt, perr := s.Memory.ProposeReplacing(acct.ID, scope, chatID, content, editedBy, sup); perr == nil {
				_, _ = s.Memory.ApproveMemory(lt.ID)
				lt.Status = "approved"
				s.Memory.RecordMemoryVersion(lt, editedBy+"_supersede", editedBy)
				s.Memory.EmbedMemoryAsync(lt.ID)
				edits++
				if s.LettaBlocks != nil {
					s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
						AccountID: acct.ID, ChatID: chatID, BlockID: lt.ID, Label: "archival",
						Op: editedBy + "_supersede", Summary: content, EditedBy: editedBy,
					})
				}
			}
			continue
		}
		if lt, perr := s.Memory.AddApprovedWithTags(acct.ID, scope, chatID, content, editedBy, ai.Tags); perr == nil {
			s.Memory.RecordMemoryVersion(lt, editedBy+"_archival", editedBy)
			s.Memory.EmbedMemoryAsync(lt.ID)
			edits++
			if s.LettaBlocks != nil {
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acct.ID, ChatID: chatID, BlockID: lt.ID, Label: "archival",
					Op: editedBy + "_archival", Summary: content, EditedBy: editedBy,
				})
			}
		}
	}
	for _, pu := range plan.PersonUpdates {
		if pu.TGUserID == 0 {
			continue
		}
		var pubPtr *string
		if strings.TrimSpace(pu.PublicNotes) != "" {
			v := strings.TrimSpace(pu.PublicNotes)
			pubPtr = &v
		}
		if pubPtr == nil && len(pu.Properties) == 0 {
			continue
		}
		if _, perr := s.Memory.UpdatePersonPublic(acct.ID, pu.TGUserID, pubPtr, pu.Properties, editedBy); perr == nil {
			edits++
			if s.LettaBlocks != nil {
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acct.ID, ChatID: chatID, BlockID: fmt.Sprintf("person:%d", pu.TGUserID), Label: "human",
					Op: editedBy + "_human", Summary: pu.PublicNotes, EditedBy: editedBy,
				})
			}
		}
	}
	return edits, nil
}

// --- Pinned task/document state (compaction survival) ---
//
// Sliding-window compaction folds evicted messages into an LLM-written
// rolling summary. That summary is lossy: in CTRB formal1 it kept one
// task's chapter list but silently dropped another task's list and a
// document's exact lines, so later turns answered "no record of that
// task/document". Ongoing task state and user-delivered documents must
// not depend on summarizer discretion, so state-bearing messages are
// pinned verbatim (deterministically, no LLM) into a chat-scoped core
// memory block before eviction. Mutable blocks ride in the volatile
// turn tail, so pinned state is present every turn after compaction.
//
// Pinning is bounded so it cannot inflate context without limit: only
// messages matching task-lifecycle / document-state patterns (or
// document-like key:value line blocks) are pinned, each item is
// truncated, and the block keeps at most pinnedMaxItems items within
// pinnedMaxTotalRunes, dropping the oldest items first. Ordinary chat
// is never pinned.
const (
	pinnedStateBlockLabel = "pinned_state"
	pinnedMaxItems        = 16
	pinnedMaxItemRunes    = 320
	pinnedMaxTotalRunes   = 2600
	// Messages longer than this are bulk material (logs, records), not
	// state definitions; only a document-like excerpt pattern can pin
	// them, and even then only the truncated head is kept.
	pinnedMaxSourceRunes = 1200
	pinnedStateHeader    = "【釘選狀態】以下為對話壓縮前保留的進行中任務／文件原文，依時間順序排列，後者更新前者；回答相關任務或文件時以此為準，不要說沒有紀錄："
	pinnedStateSep       = "\n---PIN---\n"
)

var (
	// Task lifecycle: opening / resuming / pausing / completing /
	// cancelling / changing a named task, or asking its status.
	pinnedTaskRe = regexp.MustCompile(`(?i)(開啟|建立|新增|開始|回到|恢復|繼續|暫停|擱置|完成|取消|變更|修改|更新)任務|任務\s*[A-Za-z0-9_-]*\s*(先|目前|恢復|變更|已|：|:|清單|章節)|任務.{0,16}(進行中|暫停|擱置|已完成|已取消|標記為|狀態)|(open|start|resume|pause|complete|cancel|update)\s+(the\s+)?task|task\s+\S+\s+(is\s+)?(in progress|paused|completed|cancelled|canceled)`)
	// List / chapter / document state: current contents, versioned
	// document delivery or edit instructions referencing exact lines.
	pinnedDocRe = regexp.MustCompile(`(?i)(清單|章節|文件|報告|版本).{0,14}(目前|完整|初版|最終版|定稿|原樣|加入|改成|修改|取消|插入|狀態|進行中)|(修改|變更|更新|輸出|回到).{0,12}(清單|章節|文件|報告)|(目前|完整|最終版).{0,10}(清單|章節|文件|報告|版本)|狀態為(進行中|暫停|已完成|已取消)|current\s+(list|document|version|chapters?)`)
	// Document-like body: short "key：value" / "key: value" lines.
	pinnedKVLineRe = regexp.MustCompile(`^[^：:\s][^：:]{0,15}[：:]\s*\S`)
)

// isDocumentLike reports whether content is a small structured document
// (>= 3 short key:value lines), e.g. a delivered report draft whose
// exact lines later edits refer to.
func isDocumentLike(content string) bool {
	kv := 0
	for _, l := range strings.Split(content, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || utf8.RuneCountInString(l) > 60 {
			continue
		}
		if pinnedKVLineRe.MatchString(l) {
			kv++
		}
	}
	return kv >= 3
}

// isStateBearingMessage reports whether an evicted message defines or
// updates ongoing task/document state that must survive compaction
// verbatim. User messages carry the seeds and the edit instructions;
// assistant messages are pinned only when they deliver a document-like
// body (their task restatements are derivable from the user seed +
// updates, and pinning both would double the block).
func isStateBearingMessage(role, content string) bool {
	content = strings.TrimSpace(content)
	if content == "" {
		return false
	}
	if isDocumentLike(content) {
		return true
	}
	if role != "user" {
		return false
	}
	if utf8.RuneCountInString(content) > pinnedMaxSourceRunes {
		return false
	}
	return pinnedTaskRe.MatchString(content) || pinnedDocRe.MatchString(content)
}

// pinnedItem is one pinned state excerpt. ID is the memory entry ID
// (0 for in-turn messages without one); it keeps merge order stable
// and makes re-pinning the same eviction set (compaction retry after
// a summarizer failure) idempotent instead of churning the block.
type pinnedItem struct {
	id   int64
	text string
}

func (it pinnedItem) render() string {
	if it.id > 0 {
		return fmt.Sprintf("[#%d] %s", it.id, it.text)
	}
	return it.text
}

var pinnedItemIDRe = regexp.MustCompile(`^\[#(\d+)\] `)

// pinEvictedState merges state-bearing messages from an eviction set
// into the chat's pinned_state core block. No-op when nothing matches
// or blocks are unavailable; failures are logged, never fatal to the
// compaction that triggered the pin.
func (s *Service) pinEvictedState(acct *Account, chatID int64, entries []memory.Entry) {
	s.ensureLetta()
	if s.LettaBlocks == nil || !s.LettaBlocks.Enabled() || acct == nil || chatID == 0 {
		return
	}
	var fresh []pinnedItem
	for _, e := range entries {
		if !isStateBearingMessage(e.Role, e.Content) {
			continue
		}
		item := strings.TrimSpace(e.Content)
		if r := []rune(item); len(r) > pinnedMaxItemRunes {
			item = string(r[:pinnedMaxItemRunes]) + "…"
		}
		fresh = append(fresh, pinnedItem{id: e.ID, text: item})
	}
	if len(fresh) == 0 {
		return
	}
	scopeID := fmt.Sprintf("%s:%d", acct.ID, chatID)
	var items []pinnedItem
	existing, err := s.LettaBlocks.GetByLabel("chat", scopeID, pinnedStateBlockLabel)
	if err == nil && existing != nil {
		items = parsePinnedStateItems(existing.Value)
	}
	seenID := map[int64]bool{}
	seenText := map[string]bool{}
	for _, it := range items {
		if it.id > 0 {
			seenID[it.id] = true
		}
		seenText[it.text] = true
	}
	for _, it := range fresh {
		if (it.id > 0 && seenID[it.id]) || seenText[it.text] {
			continue
		}
		if it.id > 0 {
			seenID[it.id] = true
		}
		seenText[it.text] = true
		items = append(items, it)
	}
	// Chronological order by entry ID; ID-less items keep their
	// relative order after ID-tagged ones.
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].id == 0 || items[j].id == 0 {
			return items[i].id != 0 && items[j].id == 0
		}
		return items[i].id < items[j].id
	})
	// Bounded: drop oldest first until both caps hold.
	for len(items) > 1 && (len(items) > pinnedMaxItems || pinnedStateRunes(items) > pinnedMaxTotalRunes) {
		items = items[1:]
	}
	rendered := make([]string, len(items))
	for i, it := range items {
		rendered[i] = it.render()
	}
	value := pinnedStateHeader + pinnedStateSep + strings.Join(rendered, pinnedStateSep)
	if existing != nil && existing.Value == value {
		return
	}
	if existing == nil {
		_, err = s.LettaBlocks.CreateBy(letta.Block{
			Label:       pinnedStateBlockLabel,
			Description: "系統在對話壓縮前自動釘選的進行中任務／文件原文（有界、依時間順序）。由系統維護，不要自行改寫或刪除。",
			Value:       value,
			Limit:       pinnedMaxTotalRunes + 200,
			ReadOnly:    false,
		}, "chat", scopeID, "pinned_state")
	} else {
		_, err = s.LettaBlocks.RethinkInScopes(
			[]letta.ScopeRef{{Type: "chat", ID: scopeID}},
			pinnedStateBlockLabel, value, "pinned_state")
	}
	if err != nil && s.Store != nil {
		s.Store.LogChat("warn", acct.ID, chatID, "pin evicted state failed: "+err.Error())
	}
}

func pinnedStateRunes(items []pinnedItem) int {
	n := utf8.RuneCountInString(pinnedStateHeader)
	for _, it := range items {
		n += utf8.RuneCountInString(pinnedStateSep) + utf8.RuneCountInString(it.render())
	}
	return n
}

func parsePinnedStateItems(value string) []pinnedItem {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, pinnedStateHeader)
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	var out []pinnedItem
	for _, part := range strings.Split(value, strings.TrimSpace(pinnedStateSep)) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		it := pinnedItem{text: part}
		if m := pinnedItemIDRe.FindStringSubmatch(part); m != nil {
			if id, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				it.id = id
				it.text = strings.TrimSpace(part[len(m[0]):])
			}
		}
		out = append(out, it)
	}
	return out
}
