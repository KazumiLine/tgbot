package letta

import (
	"unicode/utf8"
)

// BlockUsage reports per-block char/token occupancy for the Context Window Overview.
type BlockUsage struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	ReadOnly bool   `json:"read_only"`
	Chars    int    `json:"chars"`
	Limit    int    `json:"limit"`
	Tokens   int    `json:"tokens"`
}

// ContextWindowOverview mirrors Letta's ContextWindowOverview telemetry
// (letta/schemas/memory.py) for admin diagnostics.
type ContextWindowOverview struct {
	Model                string       `json:"model"`
	ContextLimit         int          `json:"context_limit"`
	WarnThreshold        int          `json:"warn_threshold"`
	CompactionThreshold  int          `json:"compaction_threshold"`
	SystemPromptTokens   int          `json:"system_prompt_tokens"`
	CoreMemoryTokens     int          `json:"core_memory_tokens"`
	ReadOnlyBlocksTokens int          `json:"read_only_blocks_tokens"`
	MutableBlocksTokens  int          `json:"mutable_blocks_tokens"`
	SummaryTokens        int          `json:"summary_tokens"`
	HistoryTokens        int          `json:"history_tokens"`
	HistoryMessages      int          `json:"history_messages"`
	ToolDefsTokens       int          `json:"tool_defs_tokens"`
	ArchivalCount        int          `json:"archival_count"`
	FolderFilesCount     int          `json:"folder_files_count"`
	TotalEstimatedTokens int          `json:"total_estimated_tokens"`
	UsagePercent         float64      `json:"usage_percent"`
	Blocks               []BlockUsage `json:"blocks"`
}

// EstimateTokens approximates tokens from UTF-8 rune count (~2 runes/token for mixed CJK/ASCII).
func EstimateTokens(s string) int {
	r := utf8.RuneCountInString(s)
	if r == 0 {
		return 0
	}
	return (r + 1) / 2
}

// ComputeContextOverview builds a structured ContextWindowOverview snapshot
// using the model's default context limit.
func ComputeContextOverview(
	model string,
	systemPrompt string,
	blocks []Block,
	summary string,
	historyTexts []string,
	toolDefsTokens int,
	archivalCount int,
	folderFilesCount int,
) ContextWindowOverview {
	return ComputeContextOverviewWithLimit(model, 0, systemPrompt, blocks, summary, historyTexts, toolDefsTokens, archivalCount, folderFilesCount)
}

// ComputeContextOverviewWithLimit builds a ContextWindowOverview snapshot using
// the unified model threshold (respecting overrideLimit when > 0).
func ComputeContextOverviewWithLimit(
	model string,
	overrideLimit int,
	systemPrompt string,
	blocks []Block,
	summary string,
	historyTexts []string,
	toolDefsTokens int,
	archivalCount int,
	folderFilesCount int,
) ContextWindowOverview {
	th := ModelThresholdFor(model, overrideLimit)
	ov := ContextWindowOverview{
		Model:               model,
		ContextLimit:        th.ContextWindow,
		WarnThreshold:       th.WarnTokens(),
		CompactionThreshold: th.CompactionTokens(),
		SystemPromptTokens:  EstimateTokens(systemPrompt),
		SummaryTokens:       EstimateTokens(summary),
		HistoryMessages:     len(historyTexts),
		ToolDefsTokens:      toolDefsTokens,
		ArchivalCount:       archivalCount,
		FolderFilesCount:    folderFilesCount,
		Blocks:              make([]BlockUsage, 0, len(blocks)),
	}
	for _, b := range blocks {
		if b.Hidden {
			continue
		}
		ch := utf8.RuneCountInString(b.Value)
		tok := EstimateTokens(b.Value) + EstimateTokens(b.Description) + 20
		ov.Blocks = append(ov.Blocks, BlockUsage{
			ID:       b.ID,
			Label:    b.Label,
			ReadOnly: b.ReadOnly,
			Chars:    ch,
			Limit:    b.Limit,
			Tokens:   tok,
		})
		ov.CoreMemoryTokens += tok
		if b.ReadOnly {
			ov.ReadOnlyBlocksTokens += tok
		} else {
			ov.MutableBlocksTokens += tok
		}
	}
	for _, h := range historyTexts {
		ov.HistoryTokens += EstimateTokens(h) + 4
	}
	ov.TotalEstimatedTokens = ov.SystemPromptTokens + ov.CoreMemoryTokens + ov.SummaryTokens + ov.HistoryTokens + ov.ToolDefsTokens
	if ov.ContextLimit > 0 {
		ov.UsagePercent = float64(ov.TotalEstimatedTokens) * 100.0 / float64(ov.ContextLimit)
	}
	return ov
}
