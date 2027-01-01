package main

// Token measurement by dispatch path (audit M2/M13, design §6.2).
//
// The design targets input magnitudes per path (direct 2-4k,
// dispatch ack 2-4k, subagent first iter <=6k pack, report 0-1
// calls, heartbeat idle 0) but nothing measured them. This file
// classifies every model call the bench makes and records a
// deterministic input estimate so CTRB runs can report the
// magnitudes instead of asserting them.
//
// Estimate口徑: pipeline.EstimateTokens (runes/2, the same
// estimator the context pack and compaction guard use) over
// instruction + history contents + tool name/description/schema.
// It is an order-of-magnitude ruler for comparing paths, not a
// tokenizer; actual prompt tokens from provider usage are recorded
// alongside when available (actual_prompt_tokens).
//
// Classification is by deterministic markers the pipeline itself
// emits: context-pack brief header (subagent), foreground dispatch
// rules (foreground ack), handoff notice prefix (report), report
// judge system prompt (heartbeat judgment). Everything else is
// direct. Heartbeat idle is zero model calls by construction
// (pure DB scan); the drain poll in dispatch mode is the same
// shape and reports heartbeat_idle calls=0.

import (
	"context"
	"encoding/json"
	"strings"

	"tgagent/internal/agent"
	"tgagent/internal/pipeline"
)

// pathMeasure aggregates one path class within a prompt.
type pathMeasure struct {
	Calls               int `json:"calls"`
	EstInputTokens      int `json:"est_input_tokens"`
	EstInstruction      int `json:"est_instruction_tokens"`
	EstHistory          int `json:"est_history_tokens"`
	EstToolSchema       int `json:"est_tool_schema_tokens"`
	FirstEstInputTokens int `json:"first_est_input_tokens"` // first call of the class this prompt
	ActualPromptTokens  int `json:"actual_prompt_tokens,omitempty"`
}

func classifyRun(instruction string, history []*agent.Message) string {
	var hist strings.Builder
	for _, m := range history {
		if m != nil {
			hist.WriteString(m.Content)
			hist.WriteByte('\n')
		}
	}
	h := hist.String()
	switch {
	case strings.Contains(h, "[Background subagent") || strings.Contains(h, "[Background task"):
		return "report"
	case strings.Contains(h, "任務簡報"):
		return "subagent"
	case strings.Contains(instruction, "前台調度模式"):
		return "foreground_dispatch"
	default:
		return "direct"
	}
}

func classifyGenerate(system string) string {
	if strings.Contains(system, "回報判斷器") {
		return "heartbeat_judge"
	}
	return "utility"
}

func estimateToolSchema(toolList []agent.Tool) int {
	total := 0
	for _, t := range toolList {
		if t == nil {
			continue
		}
		info, err := t.Info(context.Background())
		if err != nil || info == nil {
			continue
		}
		total += pipeline.EstimateTokens(info.Name) + pipeline.EstimateTokens(info.Desc)
		if info.ParamsOneOf != nil {
			if raw, err := json.Marshal(info.ParamsOneOf); err == nil {
				total += pipeline.EstimateTokens(string(raw))
			}
		}
	}
	return total
}

// recordRunMeasure folds one agent Run call into the per-prompt
// path measures. Called by countingRunner under its mutex.
func (c *countingRunner) recordRunMeasure(instruction string, history []*agent.Message, toolList []agent.Tool, actualPrompt int) {
	if c.measures == nil {
		c.measures = map[string]*pathMeasure{}
	}
	class := classifyRun(instruction, history)
	m := c.measures[class]
	if m == nil {
		m = &pathMeasure{}
		c.measures[class] = m
	}
	estInstr := pipeline.EstimateTokens(instruction)
	estHist := 0
	for _, msg := range history {
		if msg != nil {
			estHist += pipeline.EstimateTokens(msg.Content)
		}
	}
	estTools := estimateToolSchema(toolList)
	est := estInstr + estHist + estTools
	if m.Calls == 0 {
		m.FirstEstInputTokens = est
	}
	m.Calls++
	m.EstInputTokens += est
	m.EstInstruction += estInstr
	m.EstHistory += estHist
	m.EstToolSchema += estTools
	m.ActualPromptTokens += actualPrompt
}

// recordGenerateMeasure folds one utility Generate call in.
func (c *countingRunner) recordGenerateMeasure(system, user string) {
	if c.measures == nil {
		c.measures = map[string]*pathMeasure{}
	}
	class := classifyGenerate(system)
	m := c.measures[class]
	if m == nil {
		m = &pathMeasure{}
		c.measures[class] = m
	}
	estInstr := pipeline.EstimateTokens(system)
	estHist := pipeline.EstimateTokens(user)
	est := estInstr + estHist
	if m.Calls == 0 {
		m.FirstEstInputTokens = est
	}
	m.Calls++
	m.EstInputTokens += est
	m.EstInstruction += estInstr
	m.EstHistory += estHist
}

// measuresSnapshot returns a copy for the prompt response. In
// dispatch mode it also asserts the heartbeat-idle class: drain
// polling and heartbeat scans make zero model calls.
func (c *countingRunner) measuresSnapshot(dispatchMode bool) map[string]*pathMeasure {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]*pathMeasure, len(c.measures)+1)
	for k, v := range c.measures {
		cp := *v
		out[k] = &cp
	}
	if dispatchMode {
		if _, ok := out["heartbeat_idle"]; !ok {
			out["heartbeat_idle"] = &pathMeasure{Calls: 0}
		}
	}
	return out
}
