package letta

import (
	"fmt"
	"strings"
)

// ModelThreshold defines Letta-style context window & compaction trigger ratios
// ported from letta/services/summarizer/thresholds.py.
type ModelThreshold struct {
	ContextWindow   int     // nominal token window
	WarnRatio       float64 // MemGPT memory-pressure warning ratio
	CompactionRatio float64 // sliding-window eviction trigger ratio
	KeepFraction    float64 // fraction of messages kept verbatim on eviction
}

// ModelThresholdFor returns model-specific context window and compaction thresholds.
func ModelThresholdFor(modelName string, overrideLimit int) ModelThreshold {
	m := strings.ToLower(strings.TrimSpace(modelName))
	t := ModelThreshold{
		ContextWindow:   128000,
		WarnRatio:       0.70,
		CompactionRatio: 0.80,
		KeepFraction:    0.35,
	}
	switch {
	case strings.Contains(m, "claude"):
		t.ContextWindow = 200000
		t.WarnRatio = 0.72
		t.CompactionRatio = 0.82
	case strings.Contains(m, "gemini"):
		t.ContextWindow = 256000
		t.WarnRatio = 0.70
		t.CompactionRatio = 0.80
	case strings.Contains(m, "deepseek"):
		t.ContextWindow = 128000
		t.WarnRatio = 0.82
		t.CompactionRatio = 0.92
	case strings.Contains(m, "grok"):
		t.ContextWindow = 131072
		t.WarnRatio = 0.72
		t.CompactionRatio = 0.82
	case strings.Contains(m, "gpt-4o"), strings.Contains(m, "gpt-5"), strings.Contains(m, "o1"), strings.Contains(m, "o3"), strings.Contains(m, "o4"):
		t.ContextWindow = 128000
		t.WarnRatio = 0.70
		t.CompactionRatio = 0.80
	}
	if overrideLimit > 0 {
		t.ContextWindow = overrideLimit
	}
	return t
}

// WarnTokens returns the token count at which to emit a MemGPT memory-pressure warning.
func (t ModelThreshold) WarnTokens() int {
	return int(float64(t.ContextWindow) * t.WarnRatio)
}

// CompactionTokens returns the token count at which sliding-window eviction triggers.
func (t ModelThreshold) CompactionTokens() int {
	return int(float64(t.ContextWindow) * t.CompactionRatio)
}

// SlidingMsg is a lightweight view of a message for cutoff calculation.
type SlidingMsg struct {
	Role         string // "system" | "user" | "assistant" | "tool"
	HasToolCalls bool
	Tokens       int
}

// SelectEvictionCutoff implements Letta's sliding-window cutoff selection
// (letta/services/summarizer/summarizer_sliding_window.py).
// It returns (evictStart, evictEnd) where msgs[evictStart:evictEnd] should be
// summarized and evicted, while preserving leading system messages, keeping at
// least minKeep trailing messages (and approximately keepFraction of non-system
// messages), and never splitting an assistant tool_call from its tool results.
// Returns (0, 0) if no safe eviction window exists.
func SelectEvictionCutoff(msgs []SlidingMsg, keepFraction float64, minKeep int) (evictStart, evictEnd int) {
	if keepFraction <= 0 || keepFraction >= 0.9 {
		keepFraction = 0.35
	}
	if minKeep <= 0 {
		minKeep = 6
	}
	start := 0
	for start < len(msgs) && msgs[start].Role == "system" {
		start++
	}
	nonSys := len(msgs) - start
	if nonSys <= minKeep+2 {
		return 0, 0
	}
	keep := int(float64(nonSys) * keepFraction)
	if keep < minKeep {
		keep = minKeep
	}
	if keep >= nonSys-1 {
		return 0, 0
	}
	end := len(msgs) - keep
	// Never cut right before a tool result or right after an assistant tool_call
	// without its results: walk backward until msgs[end] is a clean boundary
	// (not a tool result) and msgs[end-1] is not an unresolved assistant tool_call.
	for end > start+1 {
		if msgs[end].Role == "tool" {
			end--
			continue
		}
		if msgs[end-1].Role == "assistant" && msgs[end-1].HasToolCalls {
			end--
			continue
		}
		break
	}
	if end <= start+1 {
		return 0, 0
	}
	return start, end
}

// MemoryPressureWarning returns the MemGPT / Letta memory-pressure reminder
// injected before sliding-window eviction so the agent can save critical facts
// into core memory blocks first.
func MemoryPressureWarning(currentTokens, limitTokens int) string {
	pct := 0
	if limitTokens > 0 {
		pct = currentTokens * 100 / limitTokens
	}
	return fmt.Sprintf("<system-reminder>[Memory Pressure Warning: context usage ~%d%% (%d/%d tokens)] "+
		"Older messages will soon be evicted into a rolling summary. "+
		"If there are important facts, preferences, or ongoing state not yet saved, "+
		"save them now using core_memory_append / core_memory_replace / archival_memory_insert.</system-reminder>",
		pct, currentTokens, limitTokens)
}

// SelfSummarizerSystemPrompt is the Letta self-summarizer instruction
// (ported from letta/services/summarizer/self_summarizer.py).
const SelfSummarizerSystemPrompt = `你是對話記憶壓縮器。請把「既有摘要」與「即將移出視窗的較舊對話」整合成一份精簡、高密度、可直接接續工作的滾動摘要。
規則：
1. 保留關鍵事實、使用者偏好、已做的決定、未完成的待辦與卡關點、人名、路徑、ID、數字與指令結果。
2. 進行中／暫停中的任務（名稱、狀態、目前完整清單或章節順序）與使用者交付的文件內容必須逐項、逐行原樣保留，不得改寫、合併或省略任何一行與數字；後續修改指令也要保留，使讀者能還原目前版本。已完成／已取消的任務只需保留結論。
3. 若新對話與舊摘要矛盾，以新對話為準並移除過時資訊；但規則 2 的任務／文件原文在任務未結束前不得因「過時」被刪除。
4. 不要編造未出現的細節，不要加入前言或客套話，直接輸出精簡摘要本身。
5. 對話中若出現「[舊規則已失效，現行值見現行規則]」，代表該處舊規則/舊值已被取代且原文已剔除：摘要只保留新值並註明舊值失效，不得還原或編造舊值，也不得把舊值寫成現行規則。`

// FormatSelfSummaryInput builds the user payload for the self-summarizer model.
func FormatSelfSummaryInput(prevSummary, evictedTranscript string) string {
	var sb strings.Builder
	if strings.TrimSpace(prevSummary) != "" {
		sb.WriteString("【既有摘要】\n")
		sb.WriteString(strings.TrimSpace(prevSummary))
		sb.WriteString("\n\n")
	}
	sb.WriteString("【即將移出視窗的較舊對話】\n")
	sb.WriteString(strings.TrimSpace(evictedTranscript))
	return sb.String()
}
