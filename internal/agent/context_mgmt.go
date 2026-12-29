package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/cloudwego/eino/schema"

	"tgagent/internal/letta"
)

const (
	defaultContextTokenLimit = 100000
	keepRecentToolMessages   = 4
	evictToolPreviewRunes    = 200
	evictToolMinContentRunes = 260
	evictedMarker            = "[evicted older tool result"
)

var (
	resultIDRe  = regexp.MustCompile("result_id[=:\\s\"']+([A-Za-z0-9_-]+)")
	thinkTagRe  = regexp.MustCompile(`(?is)<think>(.*?)</think>`)
)

// estimateMessagesTokens approximates token count as runes/2 (used only as
// fallback before the provider reports real prompt_tokens, or for newly
// appended messages since the last provider response).
func estimateMessagesTokens(msgs []*schema.Message) int {
	total := 0
	for _, m := range msgs {
		if m == nil {
			continue
		}
		total += len([]rune(m.Content)) / 2
		for _, tc := range m.ToolCalls {
			total += len([]rune(tc.Function.Arguments))/2 + 10
		}
		for _, part := range m.UserInputMultiContent {
			if part.Text != "" {
				total += len([]rune(part.Text)) / 2
			}
			if part.Image != nil {
				total += 1000
			}
		}
		total += 4
	}
	return total
}

func isDeepSeekModel(modelName string) bool {
	return strings.Contains(strings.ToLower(modelName), "deepseek")
}

// contextBudgetThreshold returns the token count at which tiered context
// compaction should engage. DeepSeek models wait until 92% of the window
// so mid-run prefix mutations don't invalidate provider prompt cache.
func contextBudgetThreshold(limit int, modelName string) int {
	return letta.ModelThresholdFor(modelName, limit).CompactionTokens()
}

func contextWarnThreshold(limit int, modelName string) int {
	return letta.ModelThresholdFor(modelName, limit).WarnTokens()
}

// extractInnerThoughts collects provider ReasoningContent and any <think>...</think>
// blocks from an assistant message (Q7: stored in agent_job_steps, never sent to Telegram).
func extractInnerThoughts(msg *schema.Message) (reasoning string, cleanedContent string) {
	if msg == nil {
		return "", ""
	}
	var parts []string
	if r := strings.TrimSpace(msg.ReasoningContent); r != "" {
		parts = append(parts, r)
	}
	content := msg.Content
	if matches := thinkTagRe.FindAllStringSubmatch(content, -1); len(matches) > 0 {
		for _, m := range matches {
			if len(m) >= 2 && strings.TrimSpace(m[1]) != "" {
				parts = append(parts, strings.TrimSpace(m[1]))
			}
		}
		content = strings.TrimSpace(thinkTagRe.ReplaceAllString(content, ""))
	}
	return strings.Join(parts, "\n\n"), content
}

// evictOlderToolResults (Tier 1) shrinks older tool-result messages (keeping
// the most recent keepRecentToolMessages intact) to a 200-rune preview plus
// any existing result_id pointer recoverable via tool_result_read.
// Returns the number of tool messages evicted and estimated tokens saved.
func evictOlderToolResults(msgs []*schema.Message, keepRecent int) (evicted int, savedTokens int) {
	if keepRecent <= 0 {
		keepRecent = keepRecentToolMessages
	}
	var toolIdxs []int
	for i, m := range msgs {
		if m != nil && m.Role == schema.Tool {
			toolIdxs = append(toolIdxs, i)
		}
	}
	if len(toolIdxs) <= keepRecent {
		return 0, 0
	}
	cutoff := len(toolIdxs) - keepRecent
	for _, idx := range toolIdxs[:cutoff] {
		m := msgs[idx]
		if strings.Contains(m.Content, evictedMarker) {
			continue
		}
		runes := []rune(m.Content)
		if len(runes) <= evictToolMinContentRunes {
			continue
		}
		before := len(runes) / 2
		preview := strings.TrimSpace(string(runes[:evictToolPreviewRunes]))
		suffix := fmt.Sprintf("\n... %s (%d chars); use tool_result_read if needed]", evictedMarker, len(runes))
		if match := resultIDRe.FindStringSubmatch(m.Content); len(match) >= 2 {
			suffix = fmt.Sprintf("\n... %s (result_id=%s, %d chars); recover full output with tool_result_read]", evictedMarker, match[1], len(runes))
		}
		replacement := preview + suffix
		cp := *m
		cp.Content = replacement
		msgs[idx] = &cp
		after := len([]rune(replacement)) / 2
		if before > after {
			savedTokens += before - after
		}
		evicted++
	}
	return evicted, savedTokens
}

// tier2SummaryCache caches the Tier 2 summary text so subsequent calls keep
// a byte-identical prefix for prompt caching.
type tier2SummaryCache struct {
	coveredCount int
	summaryText  string
}

// summarizeOlderDialogue (Tier 2) summarizes older middle turns when Tier 1
// eviction alone is not enough. Keeps leading system messages and the most
// recent tail intact, caching the summary text so repeated iterations keep
// a byte-identical prefix.
func summarizeOlderDialogue(
	ctx context.Context,
	msgs []*schema.Message,
	cache *tier2SummaryCache,
	summarize func(ctx context.Context, text string) (string, error),
) ([]*schema.Message, bool) {
	// Q4 B: Letta sliding-window cutoff preserving assistant tool_call / tool_result pairs.
	sliding := make([]letta.SlidingMsg, len(msgs))
	for i, m := range msgs {
		if m == nil {
			continue
		}
		sliding[i] = letta.SlidingMsg{
			Role:         string(m.Role),
			HasToolCalls: len(m.ToolCalls) > 0,
			Tokens:       len([]rune(m.Content)) / 2,
		}
	}
	start, end := letta.SelectEvictionCutoff(sliding, 0.35, 6)
	if end <= start {
		return msgs, false
	}

	middle := msgs[start:end]
	summary := ""
	if cache != nil && cache.coveredCount == len(middle) && cache.summaryText != "" {
		summary = cache.summaryText
	} else {
		var sb strings.Builder
		for _, m := range middle {
			if m == nil {
				continue
			}
			content := strings.TrimSpace(m.Content)
			if len([]rune(content)) > 400 {
				content = string([]rune(content)[:400]) + "..."
			}
			fmt.Fprintf(&sb, "[%s]: %s\n", m.Role, content)
		}
		prevSum := ""
		if cache != nil {
			prevSum = cache.summaryText
		}
		raw := letta.FormatSelfSummaryInput(prevSum, sb.String())
		if summarize != nil {
			if s, err := summarize(ctx, raw); err == nil && strings.TrimSpace(s) != "" {
				summary = strings.TrimSpace(s)
			}
		}
		if summary == "" {
			if len([]rune(raw)) > 1200 {
				summary = string([]rune(raw)[:1200]) + "\n...(older turns compacted)"
			} else {
				summary = raw
			}
		}
		if cache != nil {
			cache.coveredCount = len(middle)
			cache.summaryText = summary
		}
	}

	out := make([]*schema.Message, 0, start+1+len(msgs)-end)
	out = append(out, msgs[:start]...)
	out = append(out, schema.UserMessage("[Summary of earlier conversation turns]\n"+summary))
	out = append(out, msgs[end:]...)
	return out, true
}
