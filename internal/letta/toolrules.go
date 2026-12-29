package letta

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"tgagent/internal/store"
)

// ToolRuleType mirrors Letta's declarative tool rules (letta/schemas/tool_rule.py).
type ToolRuleType string

const (
	RuleInit               ToolRuleType = "run_first"
	RuleTerminal           ToolRuleType = "exit_loop"
	RuleChild              ToolRuleType = "constrain_child_tools"
	RuleMaxCountPerStep    ToolRuleType = "max_count_per_step"
	RuleRequiredBeforeExit ToolRuleType = "required_before_exit"
)

// ToolRule defines one declarative constraint on tool execution order/limits.
type ToolRule struct {
	Type          ToolRuleType `json:"type"`
	ToolName      string       `json:"tool_name"`
	Children      []string     `json:"children,omitempty"`
	MaxCountLimit int          `json:"max_count_limit,omitempty"`
}

// DefaultToolRules returns the built-in declarative tool rules applied when an
// account has not customized its own rules yet.
func DefaultToolRules() []ToolRule {
	return []ToolRule{
		{Type: RuleTerminal, ToolName: "browser_handoff"},
	}
}

const toolRulesSchema = `
CREATE TABLE IF NOT EXISTS letta_tool_rules(
 account_id TEXT PRIMARY KEY,
 rules_json TEXT NOT NULL DEFAULT '[]',
 updated_at TEXT NOT NULL
);
`

// ToolRuleStore persists per-account declarative tool rules in SQLite.
type ToolRuleStore struct {
	st *store.Store
}

func NewToolRuleStore(st *store.Store) (*ToolRuleStore, error) {
	if _, err := st.DB().Exec(toolRulesSchema); err != nil {
		return nil, err
	}
	return &ToolRuleStore{st: st}, nil
}

// Get returns the configured tool rules for accountID, or DefaultToolRules if none saved.
func (trs *ToolRuleStore) Get(accountID string) ([]ToolRule, error) {
	if trs == nil || trs.st == nil {
		return DefaultToolRules(), nil
	}
	var raw string
	err := trs.st.DB().QueryRow(`SELECT rules_json FROM letta_tool_rules WHERE account_id=?`, accountID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultToolRules(), nil
	}
	if err != nil {
		return nil, err
	}
	var rules []ToolRule
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return DefaultToolRules(), nil
	}
	return rules, nil
}

// Save replaces the tool rules for accountID.
func (trs *ToolRuleStore) Save(accountID string, rules []ToolRule) error {
	if rules == nil {
		rules = []ToolRule{}
	}
	raw, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	_, err = trs.st.DB().Exec(
		`INSERT INTO letta_tool_rules(account_id,rules_json,updated_at) VALUES(?,?,?)
		 ON CONFLICT(account_id) DO UPDATE SET rules_json=excluded.rules_json, updated_at=excluded.updated_at`,
		accountID, string(raw), store.Now(),
	)
	return err
}

// ToolRuleSolver enforces Letta ToolRules across a single agent turn.
// It is safe for concurrent use by parallel tool calls.
type ToolRuleSolver struct {
	mu           sync.Mutex
	rules        []ToolRule
	history      []string
	counts       map[string]int
	terminalTool string
}

func NewToolRuleSolver(rules []ToolRule) *ToolRuleSolver {
	return &ToolRuleSolver{
		rules:  append([]ToolRule(nil), rules...),
		counts: make(map[string]int),
	}
}

// RecordCall logs a completed tool call into the turn history.
func (s *ToolRuleSolver) RecordCall(toolName string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = append(s.history, toolName)
	s.counts[toolName]++
	for _, r := range s.rules {
		if r.Type == RuleTerminal && r.ToolName == toolName {
			s.terminalTool = toolName
			break
		}
	}
}

// TerminalTriggered returns the terminal tool name if one has already been called this turn.
func (s *ToolRuleSolver) TerminalTriggered() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminalTool
}

// ValidateCall checks whether calling toolName is permitted right now.
func (s *ToolRuleSolver) ValidateCall(toolName string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.terminalTool != "" {
		return fmt.Errorf("terminal tool %q was already called; stop calling tools and reply to the user", s.terminalTool)
	}

	// 1. InitToolRule: on first step, must be one of the init tools if any exist.
	if len(s.history) == 0 {
		var initTools []string
		for _, r := range s.rules {
			if r.Type == RuleInit {
				initTools = append(initTools, r.ToolName)
			}
		}
		if len(initTools) > 0 && !slices.Contains(initTools, toolName) {
			return fmt.Errorf("tool %q violates InitToolRule; must start with one of %v", toolName, initTools)
		}
	}

	// 2. ChildToolRule: if previous tool has children constraint, next must be in children.
	if len(s.history) > 0 {
		prev := s.history[len(s.history)-1]
		for _, r := range s.rules {
			if r.Type == RuleChild && r.ToolName == prev && len(r.Children) > 0 {
				if !slices.Contains(r.Children, toolName) {
					return fmt.Errorf("tool %q violates ChildToolRule after %q; allowed: %v", toolName, prev, r.Children)
				}
			}
		}
	}

	// 3. MaxCountPerStepToolRule: cap per-turn invocations.
	for _, r := range s.rules {
		if r.Type == RuleMaxCountPerStep && r.ToolName == toolName && r.MaxCountLimit > 0 {
			if s.counts[toolName] >= r.MaxCountLimit {
				return fmt.Errorf("tool %q reached MaxCountPerStep limit (%d)", toolName, r.MaxCountLimit)
			}
		}
	}

	return nil
}

// IsTerminal reports whether calling toolName must end the agent loop immediately.
func (s *ToolRuleSolver) IsTerminal(toolName string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rules {
		if r.Type == RuleTerminal && r.ToolName == toolName {
			return true
		}
	}
	return false
}

// MissingBeforeExit returns required tools that have not been called yet.
func (s *ToolRuleSolver) MissingBeforeExit() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var missing []string
	for _, r := range s.rules {
		if r.Type == RuleRequiredBeforeExit && s.counts[r.ToolName] == 0 {
			missing = append(missing, r.ToolName)
		}
	}
	return missing
}
