package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/memory"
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

// learnedMemory is one memory decision from the retrieval-mode learning
// model: add a new memory, supersede an existing one, or do nothing.
type learnedMemory struct {
	Action     string `json:"action"`
	Content    string `json:"content"`
	ReplacesID string `json:"replaces_id"`
}

// parseLearnedMemories accepts both the legacy string list and the
// retrieval-mode object list.
func parseLearnedMemories(out string) ([]learnedMemory, *learningProposal, error) {
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return nil, nil, fmt.Errorf("no JSON object in learning output")
	}
	var raw struct {
		Memories []json.RawMessage `json:"memories"`
		Skills   []struct {
			Name    string `json:"name"`
			Summary string `json:"summary"`
			Content string `json:"content"`
		} `json:"skills"`
	}
	if err := json.Unmarshal([]byte(out[start:end+1]), &raw); err != nil {
		return nil, nil, err
	}
	prop := &learningProposal{}
	for _, sk := range raw.Skills {
		prop.Skills = append(prop.Skills, struct {
			Name    string `json:"name"`
			Summary string `json:"summary"`
			Content string `json:"content"`
		}{sk.Name, sk.Summary, sk.Content})
	}
	var mems []learnedMemory
	for _, rm := range raw.Memories {
		var str string
		if json.Unmarshal(rm, &str) == nil {
			mems = append(mems, learnedMemory{Action: "add", Content: str})
			continue
		}
		var lm learnedMemory
		if json.Unmarshal(rm, &lm) == nil {
			if lm.Action == "" {
				lm.Action = "add"
			}
			mems = append(mems, lm)
		}
	}
	return mems, prop, nil
}

const legacyLearningPrompt = "你是學習提案器。根據操作者與助理的對話，提案值得長期記住的事實（0-2條，寧缺勿濫；" +
	"不要記一次性事項、不要記敏感憑證）與可重用 skill（0-1個，有明確重複流程才提案）。" +
	"只記有直接證據支持、已驗證的事實；助理的初步猜測、推論或「要我接著查哪一個」之類的提問不要記成事實。" +
	"只輸出 JSON：{\"memories\":[\"...\"],\"skills\":[{\"name\":\"kebab-name\",\"summary\":\"一句話\",\"content\":\"完整步驟\"}]}"

const retrievalLearningPrompt = "你是學習提案器。根據操作者與助理的對話，提案值得長期記住的事實（0-2條，寧缺勿濫；" +
	"不要記一次性事項、不要記敏感憑證）與可重用 skill（0-1個，有明確重複流程才提案）。" +
	"只記有直接證據支持、已驗證的事實；助理的初步猜測、推論或「要我接著查哪一個」之類的提問不要記成事實。" +
	"下面列出與本輪對話相似的既有記憶。每一條提案都要判斷：" +
	"若既有記憶已經包含相同內容，action 用 noop；" +
	"若新事實更新、修正或取代了某一條既有記憶（同一件事的新狀態、更正），action 用 supersede，replaces_id 填那條既有記憶的 id；" +
	"若是全新的事實，action 用 add。" +
	"只輸出 JSON：{\"memories\":[{\"action\":\"add|supersede|noop\",\"content\":\"...\",\"replaces_id\":\"\"}]," +
	"\"skills\":[{\"name\":\"kebab-name\",\"summary\":\"一句話\",\"content\":\"完整步驟\"}]}"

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
	retrieval := s.Memory != nil && s.Memory.RetrievalEnabled()
	system := legacyLearningPrompt
	user := fmt.Sprintf("操作者：%s\n助理：%s", msg.Text, reply)
	if retrieval {
		system = retrievalLearningPrompt
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		similar := s.Memory.SimilarForLearning(sctx, acct.ID, msg.ChatID, msg.ChatType, msg.Text+"\n"+reply, 5)
		cancel()
		var sb strings.Builder
		sb.WriteString("相似的既有記憶：\n")
		if len(similar) == 0 {
			sb.WriteString("（無）\n")
		}
		for _, m := range similar {
			fmt.Fprintf(&sb, "- id=%s scope=%s：%s\n", m.ID, m.Scope, m.Content)
		}
		user = sb.String() + "\n" + user
	}
	out, err := s.generateLearning(ctx, acct, system, user)
	if err != nil {
		s.Store.Log("warn", "learning proposal failed: "+err.Error())
		return
	}
	mems, prop, err := parseLearnedMemories(out)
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
	for _, lm := range mems {
		if count >= 2 {
			break
		}
		action := strings.ToLower(strings.TrimSpace(lm.Action))
		if retrieval && action == "noop" {
			continue
		}
		content := strings.TrimSpace(lm.Content)
		if redacted, changed := memory.RedactSecrets(content); changed {
			content = redacted
			if s.Store != nil {
				s.Store.LogChat("warn", acct.ID, msg.ChatID, "auto-learn: redacted sensitive data from learned memory candidate")
			}
		}
		if content == "" || len([]rune(content)) > 500 || s.memoryExists(acct.ID, content) {
			continue
		}
		count++
		replaces := ""
		if retrieval && action == "supersede" {
			if _, ok := s.Memory.ValidReplaceTarget(acct.ID, strings.TrimSpace(lm.ReplacesID), msg.ChatID, msg.ChatType); ok {
				replaces = strings.TrimSpace(lm.ReplacesID)
			}
		}
		// Learned memories are saved as pending and sent to the operator
		// for review (記憶待審 with buttons); nothing is remembered until
		// the operator approves. An existing chat/always memory grant for
		// this scope (the operator chose 本對話/永遠自動核准 before) still
		// auto-approves, same as memory_propose. Supersede proposals are
		// never auto-approved: they retire an existing memory.
		var lt *memory.LongTerm
		if replaces != "" {
			lt, err = s.Memory.ProposeReplacing(acct.ID, scope, msg.ChatID, content, source, replaces)
		} else {
			lt, err = s.Memory.Propose(acct.ID, scope, msg.ChatID, content, source)
		}
		if err != nil {
			s.Store.Log("warn", "auto-learn memory save failed: "+err.Error())
			continue
		}
		if replaces == "" && s.CheckGrant(acct.ID, msg.ChatID, "memory", MemoryPattern(scope)) {
			if err := s.Memory.SetStatus(lt.ID, "approved"); err != nil {
				s.Store.Log("warn", "auto-learn memory grant approve failed: "+err.Error())
				continue
			}
			s.Memory.EmbedMemoryAsync(lt.ID)
			s.GrantHitAudit(acct.ID, "learning", "memory", MemoryPattern(scope), "memory "+lt.ID, "")
			s.Store.LogChat("info", acct.ID, msg.ChatID,
				fmt.Sprintf("auto-learn: memory approved by grant id=%s scope=%s: %s", lt.ID, scope, content))
			continue
		}
		s.Store.LogChat("info", acct.ID, msg.ChatID,
			fmt.Sprintf("auto-learn: memory pending review id=%s scope=%s replaces=%s: %s", lt.ID, scope, replaces, content))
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

// generateLearning runs the learning proposal model: the
// memory_learning_profile_id setting when set and loadable, otherwise
// the utility model. A failure of the configured profile falls back to
// the utility model.
func (s *Service) generateLearning(ctx context.Context, acct *Account, system, user string) (string, error) {
	if id := s.Memory.RetrievalConfig().LearningProfile; id != "" {
		if p, err := s.LoadProfile(id); err == nil {
			out, err := s.Runner.Generate(ctx, acct.ID, *p, system, user)
			if err == nil {
				return out, nil
			}
			s.Store.Log("warn", "learning profile "+id+" failed, falling back to utility: "+err.Error())
		} else {
			s.Store.Log("warn", "learning profile "+id+" unavailable, using utility: "+err.Error())
		}
	}
	return s.generateUtility(ctx, acct, system, user)
}
