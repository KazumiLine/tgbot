package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/letta"
)

// scopesForToolContext returns the ordered list of Letta memory block scopes
// visible to this tool invocation (chat > subagent > account > global).
func defaultChatScope(chatType string, chatID int64) string {
	if chatType == "private" || (chatType == "" && chatID > 0) {
		return "private"
	}
	return "group"
}

func resolveMemoryScope(requested string, tc core.ToolContext) string {
	s := strings.ToLower(strings.TrimSpace(requested))
	def := defaultChatScope(tc.ChatType, tc.ChatID)
	switch s {
	case "private", "group":
		return s
	case "global":
		if tc.ChatID == 0 || tc.FullAccess || tc.Initiator == "operator" {
			return "global"
		}
		return def
	default:
		return def
	}
}

func scopesForToolContext(tc core.ToolContext) []letta.ScopeRef {
	var scopes []letta.ScopeRef
	if tc.AccountID != "" && tc.ChatID != 0 {
		scopes = append(scopes, letta.ScopeRef{Type: "chat", ID: fmt.Sprintf("%s:%d", tc.AccountID, tc.ChatID)})
	}
	if tc.RunID != "" {
		scopes = append(scopes, letta.ScopeRef{Type: "subagent", ID: tc.RunID})
	}
	if tc.AccountID != "" {
		scopes = append(scopes, letta.ScopeRef{Type: "account", ID: tc.AccountID})
	}
	scopes = append(scopes, letta.ScopeRef{Type: "global", ID: "default"})
	return scopes
}

func argStrSlice(raw json.RawMessage, key string) []string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	switch arr := v.(type) {
	case []any:
		var out []string
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		var out []string
		for _, part := range strings.Split(arr, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func hasKey(raw json.RawMessage, key string) bool {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func argStrMap(raw json.RawMessage, key string) map[string]string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(obj))
	for k, val := range obj {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if val == nil {
			out[k] = ""
		} else {
			out[k] = strings.TrimSpace(fmt.Sprint(val))
		}
	}
	return out
}

func notifyMemoryEdited(d *Deps, tc core.ToolContext, blockID, label, op, summary string) {
	if d.LettaBlocks != nil {
		d.LettaBlocks.RecordEditLog(letta.EditLogEntry{
			AccountID: tc.AccountID,
			ChatID:    tc.ChatID,
			JobID:     tc.RunID,
			BlockID:   blockID,
			Label:     label,
			Op:        op,
			Summary:   summary,
			EditedBy:  "agent",
		})
	}
	if d.OnMemoryEdit != nil {
		d.OnMemoryEdit(tc.RunID)
	}
}

func lettaSpecs() []Spec {
	return []Spec{
		{Name: "core_memory_append", Category: CatChat, Desc: "Append a new line to a writable core memory block (such as persona, working_notes, or a shared block). Changes take effect immediately.",
			Schema: objSchema(`"label":`+strProp("core memory block label, e.g. persona or working_notes")+`,"content":`+strProp("text to append"), "label", "content"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.LettaBlocks == nil && !isSubagentRun(tc) {
					return "", fmt.Errorf("core memory blocks unavailable")
				}
				label := strings.TrimSpace(argStr(args, "label"))
				content := argStr(args, "content")
				if isSubagentRun(tc) {
					return proposeMemoryAsSubagent(d, tc, resolveMemoryScope("", tc), "[core:"+label+"] "+content)
				}
				b, err := d.LettaBlocks.AppendInScopes(scopesForToolContext(tc), label, content, "agent")
				if err != nil {
					return "", err
				}
				notifyMemoryEdited(d, tc, b.ID, b.Label, "core_memory_append", content)
				return fmt.Sprintf("updated block %q (%d/%d chars)", b.Label, len([]rune(b.Value)), b.Limit), nil
			}},
		{Name: "core_memory_replace", Category: CatChat, Desc: "Replace an exact unique substring inside a writable core memory block. Changes take effect immediately.",
			Schema: objSchema(`"label":`+strProp("core memory block label")+`,"old_content":`+strProp("exact existing text to replace")+`,"new_content":`+strProp("replacement text"), "label", "old_content", "new_content"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.LettaBlocks == nil && !isSubagentRun(tc) {
					return "", fmt.Errorf("core memory blocks unavailable")
				}
				label := strings.TrimSpace(argStr(args, "label"))
				oldStr := argStr(args, "old_content")
				newStr := argStr(args, "new_content")
				if isSubagentRun(tc) {
					return proposeMemoryAsSubagent(d, tc, resolveMemoryScope("", tc), "[core:"+label+" replace] "+oldStr+" -> "+newStr)
				}
				b, err := d.LettaBlocks.ReplaceInScopes(scopesForToolContext(tc), label, oldStr, newStr, "agent")
				if err != nil {
					return "", err
				}
				notifyMemoryEdited(d, tc, b.ID, b.Label, "core_memory_replace", fmt.Sprintf("%s -> %s", oldStr, newStr))
				return fmt.Sprintf("replaced in block %q (%d/%d chars)", b.Label, len([]rune(b.Value)), b.Limit), nil
			}},
		{Name: "memory_insert", Category: CatChat, Desc: "Insert a line into a writable core memory block at a 1-based line number (-1 appends to end).",
			Schema: objSchema(`"label":`+strProp("core memory block label")+`,"new_string":`+strProp("line text to insert")+`,"insert_line":`+intProp("1-based line number, or -1 to append"), "label", "new_string"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.LettaBlocks == nil && !isSubagentRun(tc) {
					return "", fmt.Errorf("core memory blocks unavailable")
				}
				label := strings.TrimSpace(argStr(args, "label"))
				newStr := argStr(args, "new_string")
				if isSubagentRun(tc) {
					return proposeMemoryAsSubagent(d, tc, resolveMemoryScope("", tc), "[core:"+label+" insert] "+newStr)
				}
				line := int(argInt(args, "insert_line"))
				if line == 0 {
					line = -1
				}
				b, err := d.LettaBlocks.InsertLineInScopes(scopesForToolContext(tc), label, newStr, line, "agent")
				if err != nil {
					return "", err
				}
				notifyMemoryEdited(d, tc, b.ID, b.Label, "memory_insert", fmt.Sprintf("line %d: %s", line, newStr))
				return fmt.Sprintf("inserted into block %q (%d/%d chars)", b.Label, len([]rune(b.Value)), b.Limit), nil
			}},
		{Name: "memory_rethink", Category: CatChat, Desc: "Rewrite and consolidate an entire writable core memory block (useful for deduplicating or compressing a block approaching its char limit).",
			Schema: objSchema(`"label":`+strProp("core memory block label")+`,"new_memory":`+strProp("complete rewritten block content"), "label", "new_memory"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.LettaBlocks == nil && !isSubagentRun(tc) {
					return "", fmt.Errorf("core memory blocks unavailable")
				}
				label := strings.TrimSpace(argStr(args, "label"))
				newMem := argStr(args, "new_memory")
				if isSubagentRun(tc) {
					return proposeMemoryAsSubagent(d, tc, resolveMemoryScope("", tc), "[core:"+label+" rethink] "+newMem)
				}
				b, err := d.LettaBlocks.RethinkInScopes(scopesForToolContext(tc), label, newMem, "agent")
				if err != nil {
					return "", err
				}
				notifyMemoryEdited(d, tc, b.ID, b.Label, "memory_rethink", newMem)
				return fmt.Sprintf("rewrote block %q (%d/%d chars)", b.Label, len([]rune(b.Value)), b.Limit), nil
			}},
		{Name: "archival_memory_insert", Category: CatChat, Desc: "Save a durable fact or piece of knowledge directly into long-term archival memory with optional tags (takes effect immediately, no approval needed).",
			Schema: objSchema(`"content":`+strProp("fact or knowledge to archive")+`,"scope":`+strProp("private|group|global (default: current chat scope; use global only when explicitly requested by operator or clearly global)")+`,"tags":{"type":"array","items":{"type":"string"},"description":"optional tags for filtering"}`, "content"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				content := strings.TrimSpace(argStr(args, "content"))
				if content == "" {
					return "", fmt.Errorf("content is required")
				}
				scope := resolveMemoryScope(argStr(args, "scope"), tc)
				if isSubagentRun(tc) {
					return proposeMemoryAsSubagent(d, tc, scope, content)
				}
				tags := argStrSlice(args, "tags")
				source := fmt.Sprintf("%s:%d:%s", tc.Initiator, tc.SenderID, tc.SenderName)
				lt, err := d.Memory.AddApprovedWithTags(tc.AccountID, scope, tc.ChatID, content, source, tags)
				if err != nil {
					return "", err
				}
				d.Memory.EmbedMemoryAsync(lt.ID)
				notifyMemoryEdited(d, tc, lt.ID, "archival", "archival_memory_insert", content)
				return fmt.Sprintf("archived id=%s scope=%s", lt.ID, scope), nil
			}},
		{Name: "archival_memory_search", Category: CatChat, ReadOnly: true, Desc: "Actively search long-term archival memories using hybrid semantic+keyword search, with optional tags and date range filters.",
			Schema: objSchema(`"query":` + strProp("search query") + `,"tags":{"type":"array","items":{"type":"string"},"description":"optional tag filter"}` + `,"start_date":` + strProp("optional YYYY-MM-DD or RFC3339 start") + `,"end_date":` + strProp("optional YYYY-MM-DD or RFC3339 end") + `,"limit":` + intProp("max results, default 8")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				limit := int(argInt(args, "limit"))
				if limit <= 0 {
					limit = 8
				}
				hits := d.Memory.SearchArchival(ctx, tc.AccountID, tc.ChatID, tc.ChatType, argStr(args, "query"), argStrSlice(args, "tags"), argStr(args, "start_date"), argStr(args, "end_date"), limit)
				return jsonOut(hits)
			}},
		{Name: "human_memory_update", Category: CatChat, Desc: "Update a person's public notes (human_notes/public_notes) and custom KV properties in the people table. Cannot change role, trust_level, or private_notes.",
			Schema: objSchema(`"tg_user_id":` + intProp("Telegram user id (defaults to current speaker if omitted)") + `,"public_notes":` + strProp("updated public notes about this person") + `,"properties":{"type":"object","additionalProperties":{"type":"string"},"description":"key-value properties to merge (empty string deletes key)"}`),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				id := argID(args, "tg_user_id")
				if id == 0 {
					id = tc.SenderID
				}
				if id == 0 {
					return "", fmt.Errorf("tg_user_id is required")
				}
				if isSubagentRun(tc) {
					return proposeMemoryAsSubagent(d, tc, resolveMemoryScope("", tc), fmt.Sprintf("[person:%d] public_notes=%q properties=%v", id, argStr(args, "public_notes"), argStrMap(args, "properties")))
				}
				var pubPtr *string
				if hasKey(args, "public_notes") {
					v := argStr(args, "public_notes")
					pubPtr = &v
				} else if hasKey(args, "human_notes") {
					v := argStr(args, "human_notes")
					pubPtr = &v
				}
				props := argStrMap(args, "properties")
				if pubPtr == nil && len(props) == 0 {
					return "", fmt.Errorf("public_notes or properties is required")
				}
				p, err := d.Memory.UpdatePersonPublic(tc.AccountID, id, pubPtr, props, "agent")
				if err != nil {
					return "", err
				}
				notifyMemoryEdited(d, tc, fmt.Sprintf("person:%d", id), "human", "human_memory_update", p.PublicNotes)
				return jsonOut(p.Redact(personPrivateVisible(tc)))
			}},
		{Name: "open_files", Category: CatChat, ReadOnly: true, Desc: "Open and read line-numbered excerpts from documents imported into this account's knowledge-base folders.",
			Schema: objSchema(`"file_names":{"type":"array","items":{"type":"string"},"description":"file names to open (max 5)"}`+`,"offset":`+intProp("1-based start line, default 1")+`,"limit":`+intProp("max lines per file, default 120"), "file_names"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.LettaSources == nil {
					return "", fmt.Errorf("knowledge base unavailable")
				}
				return d.LettaSources.OpenFiles(tc.AccountID, argStrSlice(args, "file_names"), int(argInt(args, "offset")), int(argInt(args, "limit")))
			}},
		{Name: "grep_files", Category: CatChat, ReadOnly: true, Desc: "Search imported knowledge-base documents by keyword or regex.",
			Schema: objSchema(`"pattern":`+strProp("keyword or regex")+`,"folder_name":`+strProp("optional folder name filter")+`,"limit":`+intProp("max matching lines, default 20"), "pattern"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.LettaSources == nil {
					return "", fmt.Errorf("knowledge base unavailable")
				}
				hits, err := d.LettaSources.GrepFiles(tc.AccountID, argStr(args, "pattern"), argStr(args, "folder_name"), int(argInt(args, "limit")))
				if err != nil {
					return "", err
				}
				return jsonOut(hits)
			}},
		{Name: "semantic_search_files", Category: CatChat, ReadOnly: true, Desc: "Semantic + keyword search across documents imported into this account's knowledge-base folders.",
			Schema: objSchema(`"query":`+strProp("search query")+`,"folder_name":`+strProp("optional folder name filter")+`,"limit":`+intProp("max chunks, default 8"), "query"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.LettaSources == nil {
					return "", fmt.Errorf("knowledge base unavailable")
				}
				var embedFn letta.EmbedFunc
				if d.Memory != nil {
					embedFn = func(ectx context.Context, texts []string) ([][]float32, string, error) {
						emb, _ := d.Memory.ResolveEmbedding()
						if emb == nil {
							return nil, "", nil
						}
						v, err := emb.Embed(ectx, texts)
						return v, emb.Name(), err
					}
				}
				hits, err := d.LettaSources.SemanticSearchFiles(ctx, tc.AccountID, argStr(args, "query"), argStr(args, "folder_name"), int(argInt(args, "limit")), embedFn)
				if err != nil {
					return "", err
				}
				return jsonOut(hits)
			}},
	}
}
