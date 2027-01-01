package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/memory"
)

// CursorTaskRequest is one cursor_task dispatch handed to the pipeline,
// which persists it as a background dispatch task instead of blocking
// the agent loop on the Cursor run.
type CursorTaskRequest struct {
	Workspace   string
	Prompt      string
	Model       string
	Resume      bool
	RepoURL     string
	RepoRef     string
	Attachments []string
	MsgIDs      []int
}

// isSubagentRun reports whether this run is a background dispatch task:
// its memory writes are proposals, never approved writes (§4.5).
func isSubagentRun(tc core.ToolContext) bool {
	return tc.Initiator == "subagent" || tc.TaskID != ""
}

// proposeMemoryAsSubagent records a pending memory proposal for a
// subagent write. It never supersedes an approved (operator) value:
// replaces_id is dropped, approval is a separate operator/sleep-time act.
func proposeMemoryAsSubagent(d *Deps, tc core.ToolContext, scope, content string) (string, error) {
	if d.Memory == nil {
		return "", fmt.Errorf("memory unavailable")
	}
	source := fmt.Sprintf("subagent:%s:%d:%s", tc.TaskID, tc.SenderID, tc.SenderName)
	lt, err := d.Memory.Propose(tc.AccountID, scope, tc.ChatID, content, source)
	if err != nil {
		return "", err
	}
	notifyMemoryEdited(d, tc, lt.ID, "archival", "memory_proposal", content)
	return fmt.Sprintf("proposal pending id=%s (background subagent memory writes need approval and cannot supersede approved values)", lt.ID), nil
}

// EscapeHatchTools are the read-only lookup tools every subagent
// allowlist carries (design §4.2): when the context pack omitted
// something, the subagent can search it back instead of guessing.
// All are CatChat read-only, so merging them never trips the dispatch
// guard for non-full-access or read-only tasks.
var EscapeHatchTools = []string{
	"memory_search", "history_search", "archival_memory_search", "tool_result_read",
}

// DefaultSubagentAllowlist is the minimal tool set a background task
// gets when the brief did not specify an allowlist (design §9:
// 預設最小集). An empty allowlist must never mean "all tools" for a
// subagent. Deliberately excluded by default (the foreground can
// allowlist them explicitly when the task needs them and the parent
// holds full access): wallet/payment, browser, cursor_task,
// message_bot, schedule_*, person_upsert/delete, vault, and every
// tg_send_* (subagents never message chats directly; the gateway
// blocks those regardless of allowlist).
func DefaultSubagentAllowlist(readOnly, fullAccess bool, depth int) []string {
	out := append([]string{}, EscapeHatchTools...)
	out = append(out,
		"web_search", "web_fetch", "skill_read", "search_tools",
		"person_get", "person_list", "task_status",
		"open_files", "grep_files", "semantic_search_files",
	)
	if readOnly {
		return out
	}
	out = append(out,
		"task_question", "task_approval_request", "call_tool",
		"memory_propose", "archival_memory_insert",
		"core_memory_append", "core_memory_replace", "human_memory_update",
	)
	if depth < 2 {
		out = append(out, "dispatch_task", "run_subagent", "task_cancel", "task_steer", "task_resume")
	}
	if fullAccess {
		out = append(out,
			"bash", "file_read", "file_list", "file_write", "code_lookup",
			"tg_history", "tg_search", "tg_dialogs", "tg_download_media",
		)
	}
	return out
}

// MergeSubagentAllowlist returns the effective allowlist for a
// dispatched task: the brief's list when specified (with the
// read-only escape hatch force-merged), else the default minimal
// set for the task's privilege level.
func MergeSubagentAllowlist(specified []string, readOnly, fullAccess bool, depth int) []string {
	if len(specified) == 0 {
		return DefaultSubagentAllowlist(readOnly, fullAccess, depth)
	}
	seen := map[string]bool{}
	var out []string
	for _, name := range append(append([]string{}, specified...), EscapeHatchTools...) {
		// Direct-send tools are never part of a subagent allowlist,
		// even when specified explicitly (gateway blocks them too).
		if name == "" || seen[name] || subagentDirectSendBlocked(
			core.ToolContext{Initiator: "subagent"}, name) {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func dispatchSpecs() []Spec {
	return []Spec{
		{
			Name:     "dispatch_task",
			Category: CatChat,
			Desc: "Dispatch a durable background task to a subagent (kind=subagent) or Cursor (kind=cursor) and return immediately with a task_id. " +
				"Use for multi-step, long-running or parallelizable work so the foreground stays responsive; the result returns automatically as a handoff. " +
				"The brief must be self-contained: goal, done_criteria and output_format are all required. kind=cursor requires a full-access parent chat. " +
				"Without tool_allowlist the subagent gets a default minimal tool set (no wallet/browser/cursor/tg_send); specify tool_allowlist explicitly when it needs more. " +
				"After dispatching, ack briefly and end your turn; do not claim the work is done.",
			Schema: objSchema(
				`"goal":`+strProp("self-contained task goal for the background subagent")+
					`,"title":`+strProp("short task title")+
					`,"done_criteria":`+strProp("what finished looks like")+
					`,"output_format":`+strProp("expected output format/deliverable")+
					`,"forbidden":`+strProp("things the subagent must not do")+
					`,"kind":`+strProp("subagent (default) or cursor")+
					`,"workspace":`+strProp("cursor kind only: repo directory")+
					`,"read_only":`+boolProp("restrict subagent to read-only tools")+
					`,"tool_allowlist":{"type":"array","items":{"type":"string"},"description":"optional tool allowlist for the subagent"}`+
					`,"topic_tags":{"type":"array","items":{"type":"string"},"description":"topic tags for memory selection"}`+
					`,"token_budget":`+intProp("per-task token budget (default 60000)")+
					`,"timeout_minutes":`+intProp("task timeout in minutes (max 60)")+
					`,"notify":`+boolProp("user explicitly said 做完告訴我: report immediately, bypass merge window/quiet hours"),
				"goal", "done_criteria", "output_format",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.DispatchTask == nil {
					return "", fmt.Errorf("dispatch_task unavailable in this runtime")
				}
				brief := dispatch.Brief{
					Title:          strings.TrimSpace(argStr(args, "title")),
					Goal:           strings.TrimSpace(argStr(args, "goal")),
					DoneCriteria:   strings.TrimSpace(argStr(args, "done_criteria")),
					OutputFormat:   strings.TrimSpace(argStr(args, "output_format")),
					Forbidden:      strings.TrimSpace(argStr(args, "forbidden")),
					ReadOnly:       argBool(args, "read_only") || tc.ReadOnly,
					ToolAllowlist:  argStrSlice(args, "tool_allowlist"),
					TopicTags:      argStrSlice(args, "topic_tags"),
					TokenBudget:    argInt(args, "token_budget"),
					TimeoutMinutes: int(argInt(args, "timeout_minutes")),
					Notify:         argBool(args, "notify"),
					OriginMsgID:    tc.TriggerMsgID,
				}
				kind := strings.ToLower(strings.TrimSpace(argStr(args, "kind")))
				if kind == "" {
					kind = "subagent"
				}
				if kind == "cursor" {
					ws := strings.TrimSpace(argStr(args, "workspace"))
					if ws == "" {
						return "", fmt.Errorf("InputValidationError: dispatch_task kind=cursor requires \"workspace\"")
					}
					brief.Extra = map[string]any{"workspace": ws, "prompt": brief.Goal}
				}
				return d.DispatchTask(ctx, tc, brief, kind)
			},
		},
		{
			Name:     "task_status",
			Category: CatChat,
			ReadOnly: true,
			Desc:     "Query background dispatch task status (read-only, does not disturb execution). Omit task_id to list this chat's recent tasks.",
			Schema:   objSchema(`"task_id":` + strProp("optional task id (task_/sub_/cur_...)")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.TaskStatus == nil {
					return "", fmt.Errorf("task_status unavailable in this runtime")
				}
				return d.TaskStatus(ctx, tc, strings.TrimSpace(argStr(args, "task_id")))
			},
		},
		{
			Name:     "task_cancel",
			Category: CatChat,
			Desc:     "Cancel a background dispatch task by task_id. Running tasks checkpoint at the next step boundary, then stop.",
			Schema: objSchema(
				`"task_id":`+strProp("task id to cancel")+`,"reason":`+strProp("optional cancel reason"),
				"task_id",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.TaskCancel == nil {
					return "", fmt.Errorf("task_cancel unavailable in this runtime")
				}
				return d.TaskCancel(ctx, tc, strings.TrimSpace(argStr(args, "task_id")), strings.TrimSpace(argStr(args, "reason")))
			},
		},
		{
			Name:     "task_steer",
			Category: CatChat,
			Desc:     "Steer a background dispatch task: add/correct requirements. Running tasks receive it at the next step boundary; waiting tasks wake with it as the answer.",
			Schema: objSchema(
				`"task_id":`+strProp("task id to steer")+`,"text":`+strProp("supplement/correction for the task"),
				"task_id", "text",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.TaskSteer == nil {
					return "", fmt.Errorf("task_steer unavailable in this runtime")
				}
				return d.TaskSteer(ctx, tc, strings.TrimSpace(argStr(args, "task_id")), strings.TrimSpace(argStr(args, "text")))
			},
		},
		{
			Name:     "task_resume",
			Category: CatChat,
			Desc: "Resume a paused background dispatch task (budget/retry exhausted) or a failed task whose error was transient, from its last checkpoint. " +
				"extra_token_budget appends to the task token budget (budget-paused tasks need this or they pause again). " +
				"force=true also resumes a permanently-failed task. Only the task owner (same chat/sender, or the operator) may resume it.",
			Schema: objSchema(
				`"task_id":`+strProp("task id to resume")+
					`,"extra_token_budget":`+intProp("tokens to add to the task budget")+
					`,"extra_attempts":`+intProp("extra attempts to grant beyond the current cap")+
					`,"force":`+boolProp("resume even if the failure was permanent"),
				"task_id",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.TaskResume == nil {
					return "", fmt.Errorf("task_resume unavailable in this runtime")
				}
				return d.TaskResume(ctx, tc, strings.TrimSpace(argStr(args, "task_id")),
					argInt(args, "extra_token_budget"), int(argInt(args, "extra_attempts")), argBool(args, "force"))
			},
		},
		{
			Name:     "task_question",
			Category: CatChat,
			Desc: "Background subagent only: ask the operator/foreground a question and park the task (waiting_input, no resources held). " +
				"After calling this, end your turn immediately; you will be resumed with the answer.",
			Schema: objSchema(
				`"question":`+strProp("question needing an operator/foreground decision")+
					`,"options":{"type":"array","items":{"type":"string"},"description":"optional discrete choices"}`,
				"question",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.TaskQuestion == nil || tc.TaskID == "" {
					return "", fmt.Errorf("task_question is only available inside a background dispatch task")
				}
				return d.TaskQuestion(ctx, tc, strings.TrimSpace(argStr(args, "question")), argStrSlice(args, "options"), false)
			},
		},
		{
			Name:     "task_approval_request",
			Category: CatChat,
			Desc: "Background subagent only: request operator approval for a sensitive action and park the task (waiting_approval). " +
				"After calling this, end your turn immediately. Payment itself always goes through the existing payment approval gate; you cannot approve your own request.",
			Schema: objSchema(
				`"action":`+strProp("action needing approval")+`,"detail":`+strProp("parameters/risk summary"),
				"action",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.TaskQuestion == nil || tc.TaskID == "" {
					return "", fmt.Errorf("task_approval_request is only available inside a background dispatch task")
				}
				q := strings.TrimSpace(argStr(args, "action"))
				if detail := strings.TrimSpace(argStr(args, "detail")); detail != "" {
					q += "\n" + detail
				}
				return d.TaskQuestion(ctx, tc, q, nil, true)
			},
		},
		{
			Name:     "watch_manage",
			Category: CatChat,
			Desc: "Manage the proactive watchlist （關注清單）: items the heartbeat patrols on an interval with a read-only background task " +
				"(silent unless something anomalous is found). Operator only. Actions: add (title+prompt+interval_hours), list, remove (id), toggle (id+enabled). " +
				"Patrols require dispatch_proactive_enabled=1 and are daily-capped.",
			Schema: objSchema(
				`"action":`+strProp("add|list|remove|toggle")+
					`,"id":`+strProp("watch item id (remove/toggle)")+
					`,"title":`+strProp("short title (add)")+
					`,"prompt":`+strProp("what to check each patrol (add); read-only checks only")+
					`,"interval_hours":`+intProp("patrol interval hours, min 1, default 24 (add)")+
					`,"enabled":`+boolProp("toggle target state"),
				"action",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.WatchManage == nil {
					return "", fmt.Errorf("watch_manage unavailable in this runtime")
				}
				return d.WatchManage(ctx, tc,
					strings.TrimSpace(argStr(args, "action")),
					strings.TrimSpace(argStr(args, "id")),
					strings.TrimSpace(argStr(args, "title")),
					strings.TrimSpace(argStr(args, "prompt")),
					int(argInt(args, "interval_hours")),
					argBool(args, "enabled"))
			},
		},
		{
			Name:     "history_search",
			Category: CatChat,
			ReadOnly: true,
			Desc:     "Read-only full-text search of past conversation history (escape hatch when a context pack omitted older messages). Alias of memory_search.",
			Schema: objSchema(`"query":` + strProp("keywords") +
				`,"chat_id":` + intProp("optional chat_id filter, 0=all chats") +
				`,"limit":` + intProp("max results, default 30")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				return runHistorySearch(d, tc, args)
			},
		},
	}
}

// runHistorySearch is the shared implementation behind memory_search and
// history_search.
func runHistorySearch(d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
	if d.Memory == nil {
		return "", fmt.Errorf("memory unavailable")
	}
	limit := int(argInt(args, "limit"))
	if limit <= 0 {
		limit = 30
	}
	entries, err := d.Memory.SearchFTSFiltered(tc.AccountID, argStr(args, "query"), historySearchOptions(args, limit))
	if err != nil {
		return "", err
	}
	return jsonOut(entries)
}

func historySearchOptions(args json.RawMessage, limit int) memory.SearchFTSOptions {
	return memory.SearchFTSOptions{
		Roles:     argStrSlice(args, "roles"),
		StartDate: argStr(args, "start_date"),
		EndDate:   argStr(args, "end_date"),
		ChatID:    argInt(args, "chat_id"),
		Limit:     limit,
	}
}
