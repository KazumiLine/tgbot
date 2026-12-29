package pipeline

import (
	"context"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/letta"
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

// lettaBlocksSplit fetches all core memory blocks mounted for (account, chat)
// and splits them into read-only (stable prefix) and mutable (volatile tail).
func (s *Service) lettaBlocksSplit(acct *Account, chatID int64) (readOnly, mutable []letta.Block) {
	s.ensureLetta()
	if s.LettaBlocks == nil || !s.LettaBlocks.Enabled() || acct == nil {
		return nil, nil
	}
	_, _ = s.LettaBlocks.EnsurePersonaBlock(acct.ID, acct.Persona)
	blocks, err := s.LettaBlocks.ListForScopes(lettaScopesFor(acct.ID, chatID, ""))
	if err != nil || len(blocks) == 0 {
		return nil, nil
	}
	return letta.SplitBlocksByReadOnly(blocks)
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
		_ = s.RunSleepTimeConsolidation(lctx, acct, chatID, chatType)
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
				_ = s.RunSleepTimeConsolidation(lctx, acct, st.ChatID, chatType)
				cancel()
			}
		}
	}
}

// RunSleepTimeConsolidation runs one background sleep-time memory consolidation
// pass for (acct, chatID): reads unconsolidated messages, dedupes/rethinks core
// memory blocks, inserts archival memories directly (no approval), and updates
// public person notes/properties.
func (s *Service) RunSleepTimeConsolidation(ctx context.Context, acct *Account, chatID int64, chatType string) error {
	s.ensureLetta()
	if s.LettaSleepTime == nil || s.Memory == nil || acct == nil || chatID == 0 {
		return nil
	}
	state := s.LettaSleepTime.GetState(acct.ID, chatID)
	entries, err := s.Memory.After(acct.ID, chatID, state.LastMsgID)
	if err != nil || len(entries) == 0 {
		return err
	}
	lastID := entries[len(entries)-1].ID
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
		return err
	}
	plan, err := letta.ParseConsolidationPlan(raw)
	if err != nil {
		// Still advance cursor so malformed utility output doesn't spin forever.
		_ = s.LettaSleepTime.MarkConsolidated(acct.ID, chatID, lastID)
		return err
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
				updated, berr = s.LettaBlocks.AppendInScopes(scopes, label, be.Content, "sleeptime")
			case "replace":
				updated, berr = s.LettaBlocks.ReplaceInScopes(scopes, label, be.OldContent, be.NewContent, "sleeptime")
			case "rethink":
				updated, berr = s.LettaBlocks.RethinkInScopes(scopes, label, be.Content, "sleeptime")
			}
			if berr == nil && updated != nil {
				edits++
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acct.ID,
					ChatID:    chatID,
					BlockID:   updated.ID,
					Label:     updated.Label,
					Op:        "sleeptime_" + be.Op,
					Summary:   be.Content + be.NewContent,
					EditedBy:  "sleeptime",
				})
			}
		}
	}
	for _, ai := range plan.ArchivalInserts {
		content := strings.TrimSpace(ai.Content)
		if content == "" {
			continue
		}
		scope := strings.TrimSpace(ai.Scope)
		if scope == "chat" {
			if chatType == "private" {
				scope = "private"
			} else {
				scope = "group"
			}
		} else if scope != "global" && scope != "private" && scope != "group" {
			scope = "global"
		}
		sup := strings.TrimSpace(ai.Supersedes)
		if sup != "" {
			if lt, perr := s.Memory.ProposeReplacing(acct.ID, scope, chatID, content, "sleeptime", sup); perr == nil {
				_, _ = s.Memory.ApproveMemory(lt.ID)
				s.Memory.EmbedMemoryAsync(lt.ID)
				edits++
				if s.LettaBlocks != nil {
					s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
						AccountID: acct.ID, ChatID: chatID, BlockID: lt.ID, Label: "archival",
						Op: "sleeptime_supersede", Summary: content, EditedBy: "sleeptime",
					})
				}
			}
			continue
		}
		if lt, perr := s.Memory.AddApprovedWithTags(acct.ID, scope, chatID, content, "sleeptime", ai.Tags); perr == nil {
			s.Memory.EmbedMemoryAsync(lt.ID)
			edits++
			if s.LettaBlocks != nil {
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acct.ID, ChatID: chatID, BlockID: lt.ID, Label: "archival",
					Op: "sleeptime_archival", Summary: content, EditedBy: "sleeptime",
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
		if _, perr := s.Memory.UpdatePersonPublic(acct.ID, pu.TGUserID, pubPtr, pu.Properties, "sleeptime"); perr == nil {
			edits++
			if s.LettaBlocks != nil {
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acct.ID, ChatID: chatID, BlockID: fmt.Sprintf("person:%d", pu.TGUserID), Label: "human",
					Op: "sleeptime_human", Summary: pu.PublicNotes, EditedBy: "sleeptime",
				})
			}
		}
	}
	if edits > 0 && s.Store != nil {
		s.Store.LogChat("info", acct.ID, chatID, fmt.Sprintf("sleeptime consolidated %d memory edits", edits))
	}
	return s.LettaSleepTime.MarkConsolidated(acct.ID, chatID, lastID)
}
