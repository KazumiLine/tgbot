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

// learnFromRun is the post-run auto-learning step (OpenBot personal
// edition style): the utility model extracts 0-2 long-term memories and
// at most one skill. Skills are enabled immediately. Memories are saved
// as pending (unless a memory grant covers the scope) and the operator
// gets a 記憶待審 notice with approve/deny buttons in Telegram. Each
// learned item is also recorded as an info line in app_logs, and the
// operator can review, edit or delete it in the Web Admin UI.
// Only triggered from operator conversations to
// avoid noise; gated by the learning_enabled setting. Runs async after
// the reply is sent.
func (s *Service) learnFromRun(ctx context.Context, acct *Account, msg core.IncomingMessage, reply string) {
	if !s.learningEnabled() || !msg.IsOperator {
		return
	}
	out, err := s.generateUtility(ctx, acct,
		"你是學習提案器。根據操作者與助理的對話，提案值得長期記住的事實（0-2條，寧缺勿濫；"+
			"不要記一次性事項、不要記敏感憑證）與可重用 skill（0-1個，有明確重複流程才提案）。"+
			"只記有直接證據支持、已驗證的事實；助理的初步猜測、推論或「要我接著查哪一個」之類的提問不要記成事實。"+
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
		// Learned memories are saved as pending and sent to the operator
		// for review (記憶待審 with buttons); nothing is remembered until
		// the operator approves. An existing chat/always memory grant for
		// this scope (the operator chose 本對話/永遠自動核准 before) still
		// auto-approves, same as memory_propose.
		lt, err := s.Memory.Propose(acct.ID, scope, msg.ChatID, content, source)
		if err != nil {
			s.Store.Log("warn", "auto-learn memory save failed: "+err.Error())
			continue
		}
		if s.CheckGrant(acct.ID, msg.ChatID, "memory", MemoryPattern(scope)) {
			if err := s.Memory.SetStatus(lt.ID, "approved"); err != nil {
				s.Store.Log("warn", "auto-learn memory grant approve failed: "+err.Error())
				continue
			}
			s.GrantHitAudit(acct.ID, "learning", "memory", MemoryPattern(scope), "memory "+lt.ID)
			s.Store.LogChat("info", acct.ID, msg.ChatID,
				fmt.Sprintf("auto-learn: memory approved by grant id=%s scope=%s: %s", lt.ID, scope, content))
			continue
		}
		s.Store.LogChat("info", acct.ID, msg.ChatID,
			fmt.Sprintf("auto-learn: memory pending review id=%s scope=%s: %s", lt.ID, scope, content))
		if err := s.NotifyMemoryReview(ctx, acct.ID, lt.ID, scope, content); err != nil {
			s.Store.LogChat("warn", acct.ID, msg.ChatID, "auto-learn: memory review notice failed: "+err.Error())
		}
	}
	// Skill: written enabled=1 (active immediately).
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
			VALUES(?,?,?,?,?,1,?)`, id, acct.ID, name, summary, content, store.Now()); err != nil {
			s.Store.Log("warn", "auto-learn skill save failed: "+err.Error())
			continue
		}
		s.Store.LogChat("info", acct.ID, msg.ChatID,
			fmt.Sprintf("auto-learn: skill auto-enabled id=%s name=%s: %s", id, name, summary))
	}
}

func (s *Service) memoryExists(accountID, content string) bool {
	var n int
	_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM memories
		WHERE account_id=? AND content=? AND status IN ('pending','approved')`,
		accountID, content).Scan(&n)
	return n > 0
}
