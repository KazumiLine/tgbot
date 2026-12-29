package pipeline

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/letta"
)

// Operator commands (private chat):
//   approve <id> [once|chat|always]   tiered approval (default once)
//   deny <id> / reject <id>
//   answer <id> <text>                answer an ask_person question
//   排程 <自然語言>                    natural-language routine creation
//   記住 <內容>                        handled in handleRemember (any chat)
//
// Every execution is audit-first: AuditIntent before, AuditFinish after
// (sudo/payment included).

var (
	approveRe  = regexp.MustCompile(`(?i)^(approve|deny|reject)\s+([a-z0-9]+)(?:\s+(once|chat|always))?\s*$`)
	answerRe   = regexp.MustCompile(`(?is)^answer\s+([a-z0-9]+)\s+(.+)$`)
	scheduleRe = regexp.MustCompile(`(?s)^排程[\s:：]+(.+)$`)
	rememberRe = regexp.MustCompile(`(?s)^記住[\s:：]*(.+)$`)
)

// handleRemember: operator explicitly saying 「記住 X」 writes an
// approved memory directly (no pending review) and confirms.
func (s *Service) handleRemember(msg core.IncomingMessage) bool {
	text := strings.TrimSpace(msg.Text)
	if !strings.HasPrefix(text, "記住") {
		return false
	}
	ctx := context.Background()
	m := rememberRe.FindStringSubmatch(text)
	if m == nil || strings.TrimSpace(m[1]) == "" {
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, "用法：記住 <要記住的內容>", 0)
		return true
	}
	content := strings.TrimSpace(m[1])
	scope := "private"
	if msg.ChatType != "private" {
		scope = "group"
	}
	source := fmt.Sprintf("operator:%d", msg.SenderID)
	auditID := s.Store.AuditIntent(msg.AccountID, "operator", "memory_remember", content)
	lt, err := s.Memory.AddApproved(msg.AccountID, scope, msg.ChatID, content, source)
	if err == nil {
		_ = s.Memory.SetPinned(lt.ID, true)
		lt.Pinned = true
		s.Memory.RecordMemoryVersion(lt, "operator_remember", "operator")
		s.Memory.EmbedMemoryAsync(lt.ID)
		s.ensureLetta()
		if s.LettaBlocks != nil {
			s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
				AccountID: msg.AccountID,
				ChatID:    msg.ChatID,
				BlockID:   lt.ID,
				Label:     "archival",
				Op:        "operator_remember",
				Summary:   content,
				EditedBy:  "operator",
			})
		}
	}
	if err != nil {
		s.Store.AuditFinish(auditID, "", err.Error())
		s.Store.LogChat("error", msg.AccountID, msg.ChatID, "記住 failed: "+err.Error())
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, "剛剛沒記成功，晚點再試一次。", 0)
		return true
	}
	s.Store.AuditFinish(auditID, "approved memory "+lt.ID, "")
	s.sendBubbles(ctx, msg.AccountID, msg.ChatID,
		fmt.Sprintf("已記住（id=%s scope=%s）：%s", lt.ID, scope, content), 0)
	return true
}

func (s *Service) handleOperatorCommand(msg core.IncomingMessage) bool {
	text := strings.TrimSpace(msg.Text)
	ctx := context.Background()

	if m := answerRe.FindStringSubmatch(text); m != nil {
		id, answer := m[1], strings.TrimSpace(m[2])
		auditID := s.Store.AuditIntent(msg.AccountID, "operator", "ask_person_answer", id)
		res, err := s.Store.DB().Exec(
			`UPDATE approvals SET answer=?, status='answered' WHERE id=? AND status='pending'`,
			answer, id)
		reply := "已回答 " + id
		errText := ""
		if err != nil {
			reply, errText = "剛剛沒送出成功，晚點再試一次。", err.Error()
			s.Store.LogChat("error", msg.AccountID, msg.ChatID, "answer "+id+" failed: "+err.Error())
		} else if n, _ := res.RowsAffected(); n == 0 {
			reply = "找不到待回答的問題 " + id + "（可能已逾時或已回答）"
			errText = "no pending approval"
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	if m := scheduleRe.FindStringSubmatch(text); m != nil {
		auditID := s.Store.AuditIntent(msg.AccountID, "operator", "schedule_create_nl", m[1])
		reply := s.createRoutineNL(ctx, msg, strings.TrimSpace(m[1]))
		errText := ""
		if strings.HasPrefix(reply, "排程失敗") {
			errText = reply
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	m := approveRe.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	verb, id := strings.ToLower(m[1]), m[2]
	scope := strings.ToLower(m[3])
	if scope == "" {
		scope = "once"
	}
	approve := verb == "approve"
	meta := s.getApprovalMeta(id)
	originChat := meta.ChatID
	if originChat == 0 {
		originChat = msg.ChatID
	}
	accountID := msg.AccountID
	if meta.AccountID != "" {
		accountID = meta.AccountID
	}
	// maybeGrant records a chat/always grant after a successful approve.
	maybeGrant := func(kind, pattern string) string {
		if !approve || scope == "once" {
			return ""
		}
		grantScope, chatID := "account", int64(0)
		if scope == "chat" {
			grantScope, chatID = "chat", originChat
		}
		if err := s.CreateGrant(accountID, grantScope, chatID, kind, pattern); err != nil {
			s.Store.LogChat("error", accountID, originChat, "grant create failed: "+err.Error())
			return "（這次授權沒存成功）"
		}
		if scope == "chat" {
			return fmt.Sprintf("（已授權本對話同類自動核准 pattern=%s）", pattern)
		}
		return fmt.Sprintf("（已授權此帳號永遠自動核准 pattern=%s；付款仍受錢包限額）", pattern)
	}

	// Payment intent?
	var payStatus, asset, toAddr string
	if err := s.Store.DB().QueryRow(
		`SELECT status,asset,to_address FROM payment_intents WHERE id=?`, id).
		Scan(&payStatus, &asset, &toAddr); err == nil {
		auditID := s.Store.AuditIntent(accountID, "operator", "payment_"+verb, id)
		reply, errText := "", ""
		if approve && s.ApprovePayment != nil {
			var err error
			reply, err = s.ApprovePayment(ctx, accountID, id)
			if err != nil {
				reply, errText = "付款沒有處理成功，詳細原因記在後台日誌。", err.Error()
				s.Store.LogChat("error", accountID, msg.ChatID, "payment "+verb+" "+id+" failed: "+err.Error())
			} else {
				reply += maybeGrant("payment", PaymentPattern(asset, toAddr))
			}
		} else if s.RejectPayment != nil {
			var err error
			reply, err = s.RejectPayment(ctx, accountID, id)
			if err != nil {
				reply, errText = "付款沒有處理成功，詳細原因記在後台日誌。", err.Error()
				s.Store.LogChat("error", accountID, msg.ChatID, "payment "+verb+" "+id+" failed: "+err.Error())
			}
		} else {
			reply, errText = "付款通道未設定", "no payment handler"
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	// Long-term memory?
	if lt, err := s.Memory.GetFull(id); err == nil {
		auditID := s.Store.AuditIntent(accountID, "operator", "memory_"+verb, id)
		st := "approved"
		if !approve {
			st = "rejected"
		}
		errText := ""
		superseded := false
		if approve {
			superseded, err = s.Memory.ApproveMemory(id)
			if err != nil {
				errText = err.Error()
			}
		} else if err := s.Memory.SetStatus(id, st); err != nil {
			errText = err.Error()
		}
		if approve && errText == "" {
			s.Memory.EmbedMemoryAsync(id)
			if superseded {
				if full, ferr := s.Memory.GetFull(id); ferr == nil && full.ReplacesID != "" {
					s.Memory.DeleteVector(full.ReplacesID)
				}
			}
		}
		reply := "記憶已" + st
		if superseded {
			reply = "記憶已核准，舊記憶已標記為被取代"
		}
		// Supersede approvals do not create auto-approve grants.
		if errText == "" && lt.ReplacesID == "" {
			reply += maybeGrant("memory", MemoryPattern(lt.Scope))
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	// Pending skill proposal (enabled=0)?
	var skillName string
	var skillEnabled int
	if err := s.Store.DB().QueryRow(`SELECT name,enabled FROM skills WHERE id=?`, id).
		Scan(&skillName, &skillEnabled); err == nil && skillEnabled == 0 {
		auditID := s.Store.AuditIntent(accountID, "operator", "skill_"+verb, id)
		reply := "Skill " + skillName + " 維持停用"
		errText := ""
		if approve {
			if _, err := s.Store.DB().Exec(`UPDATE skills SET enabled=1 WHERE id=?`, id); err != nil {
				reply, errText = "Skill 這次沒啟用成功。", err.Error()
				s.Store.LogChat("error", accountID, msg.ChatID, "skill approve "+id+" failed: "+err.Error())
			} else {
				reply = "Skill " + skillName + " 已啟用"
			}
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	// Generic approval (sudo / budget / ask_person / ...).
	var kind, payload string
	if err := s.Store.DB().QueryRow(
		`SELECT kind,payload FROM approvals WHERE id=? AND status='pending'`, id).
		Scan(&kind, &payload); err == nil {
		auditID := s.Store.AuditIntent(accountID, "operator", kind+"_"+verb, payload)
		st := "approved"
		if !approve {
			st = "rejected"
		}
		_, _ = s.Store.DB().Exec(`UPDATE approvals SET status=? WHERE id=?`, st, id)
		reply, errText := "已"+st, ""
		switch {
		case approve && kind == "sudo":
			out, runErr := runApprovedSudo(ctx, payload)
			if runErr != nil {
				out += "\nerror: " + runErr.Error()
				errText = runErr.Error()
			}
			reply = out + maybeGrant("sudo", SudoPattern(payload))
		case approve && kind == "budget":
			// Budget approval releases the account for today only;
			// chat/always do not create a standing grant.
			if err := s.Store.SetSetting("budget_override:"+accountID, todayUTC()); err != nil {
				errText = err.Error()
			}
			reply = "已放行今日預算（明日重新計算）"
		case approve:
			reply += maybeGrant(kind, PatternFor(kind, payload))
		}
		s.Store.AuditFinish(auditID, reply, errText)
		s.sendBubbles(ctx, msg.AccountID, msg.ChatID, reply, 0)
		return true
	}

	s.sendBubbles(ctx, msg.AccountID, msg.ChatID, "找不到待審項目 "+id, 0)
	return true
}
