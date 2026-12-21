package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// learningEnabled reads the learning_enabled setting (default on).
func (s *Service) learningEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(s.Store.GetSetting("learning_enabled")))
	return v != "0" && v != "false" && v != "off"
}

type learningProposal struct {
	Memories []string `json:"memories"`
	Skills   []struct {
		Name    string `json:"name"`
		Summary string `json:"summary"`
		Content string `json:"content"`
	} `json:"skills"`
}

// parseLearningProposal extracts the JSON object from utility output.
func parseLearningProposal(out string) (*learningProposal, error) {
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("no JSON object in learning output")
	}
	var p learningProposal
	if err := json.Unmarshal([]byte(out[start:end+1]), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// learnFromRun is the post-run auto-learning step: the utility model
// proposes 0-2 long-term memories (pending review, or auto-approved on
// grant hit) and at most one skill (written enabled=0 pending review).
// Only triggered from operator conversations to avoid noise; gated by
// the learning_enabled setting. Runs async after the reply is sent.
func (s *Service) learnFromRun(ctx context.Context, acct *Account, msg core.IncomingMessage, reply string) {
	if !s.learningEnabled() || !msg.IsOperator {
		return
	}
	out, err := s.generateUtility(ctx, acct,
		"你是學習提案器。根據操作者與助理的對話，提案值得長期記住的事實（0-2條，寧缺勿濫；"+
			"不要記一次性事項、不要記敏感憑證）與可重用 skill（0-1個，有明確重複流程才提案）。"+
			"只輸出 JSON：{\"memories\":[\"...\"],\"skills\":[{\"name\":\"kebab-name\",\"summary\":\"一句話\",\"content\":\"完整步驟\"}]}",
		fmt.Sprintf("操作者：%s\n助理：%s", msg.Text, reply))
	if err != nil {
		s.Store.Log("warn", "learning proposal failed: "+err.Error())
		return
	}
	prop, err := parseLearningProposal(out)
	if err != nil {
		s.Store.Log("warn", "learning proposal parse: "+err.Error())
		return
	}
	scope := "private"
	if msg.ChatType != "private" {
		scope = "group"
	}
	source := fmt.Sprintf("learning:operator:%d", msg.SenderID)
	var notes []string
	count := 0
	for _, content := range prop.Memories {
		if count >= 2 {
			break
		}
		content = strings.TrimSpace(content)
		if content == "" || len([]rune(content)) > 500 || s.memoryExists(acct.ID, content) {
			continue
		}
		count++
		if s.CheckGrant(acct.ID, msg.ChatID, "memory", MemoryPattern(scope)) {
			lt, err := s.Memory.AddApproved(acct.ID, scope, msg.ChatID, content, source)
			if err == nil {
				s.GrantHitAudit(acct.ID, "memory", "memory", MemoryPattern(scope),
					"auto-approved memory "+lt.ID)
				notes = append(notes, fmt.Sprintf("記憶已自動核准（grant）id=%s：%s", lt.ID, content))
			}
			continue
		}
		lt, err := s.Memory.Propose(acct.ID, scope, msg.ChatID, content, source)
		if err == nil {
			s.SetApprovalMeta(lt.ID, acct.ID, msg.ChatID, "memory")
			notes = append(notes, fmt.Sprintf("記憶待審 id=%s scope=%s：%s\n核准：approve %s（chat/always 可自動核准同 scope）拒絕：deny %s",
				lt.ID, scope, content, lt.ID, lt.ID))
		}
	}
	// Skill proposal: written disabled (enabled=0) pending operator
	// review; approve <id> enables it, deny <id> leaves it disabled.
	for _, sk := range prop.Skills[:min(1, len(prop.Skills))] {
		name := strings.TrimSpace(sk.Name)
		summary := strings.TrimSpace(sk.Summary)
		content := strings.TrimSpace(sk.Content)
		if name == "" || summary == "" || content == "" || len([]rune(content)) > 8000 {
			continue
		}
		var n int
		_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM skills WHERE account_id=? AND name=?`,
			acct.ID, name).Scan(&n)
		if n > 0 {
			continue
		}
		id := secrets.NewID()
		if _, err := s.Store.DB().Exec(`INSERT INTO skills(id,account_id,name,summary,content,enabled,created_at)
			VALUES(?,?,?,?,?,0,?)`, id, acct.ID, name, summary, content, store.Now()); err == nil {
			s.SetApprovalMeta(id, acct.ID, msg.ChatID, "memory")
			notes = append(notes, fmt.Sprintf("Skill 待審 id=%s name=%s：%s\n啟用：approve %s　不啟用：deny %s",
				id, name, summary, id, id))
		}
	}
	if len(notes) > 0 {
		_ = s.NotifyOperator(ctx, acct.ID, "學習提案：\n"+strings.Join(notes, "\n"))
	}
}

func (s *Service) memoryExists(accountID, content string) bool {
	var n int
	_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM memories
		WHERE account_id=? AND content=? AND status IN ('pending','approved')`,
		accountID, content).Scan(&n)
	return n > 0
}
