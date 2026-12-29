package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"tgagent/internal/letta"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

func (s *Server) ensureLettaStores() {
	if s.Store == nil {
		return
	}
	if s.LettaBlocks == nil {
		if bs, err := letta.NewBlockStore(s.Store); err == nil {
			s.LettaBlocks = bs
			_ = bs.MigrateAllAccounts()
		}
	}
	if s.LettaSources == nil {
		if ss, err := letta.NewSourceStore(s.Store); err == nil {
			s.LettaSources = ss
		}
	}
	if s.LettaToolRules == nil {
		if trs, err := letta.NewToolRuleStore(s.Store); err == nil {
			s.LettaToolRules = trs
		}
	}
	if s.LettaSleepTime == nil {
		if sts, err := letta.NewSleepTimeStore(s.Store); err == nil {
			s.LettaSleepTime = sts
		}
	}
}

func (s *Server) listLettaBlocks(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	if s.LettaBlocks == nil {
		writeJSON(w, 200, []any{})
		return
	}
	acctID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	var (blocks []letta.Block; err error)
	if acctID != "" {
		blocks, err = s.LettaBlocks.ListForScopes([]letta.ScopeRef{
			{Type: "account", ID: acctID},
			{Type: "global", ID: "default"},
		})
		// Also include chat-scoped blocks belonging to this account
		if err == nil {
			if all, aerr := s.LettaBlocks.ListAll(); aerr == nil {
				seen := map[string]bool{}
				for _, b := range blocks {
					seen[b.ID] = true
				}
				prefix := acctID + ":"
				for _, b := range all {
					if seen[b.ID] {
						continue
					}
					for _, l := range b.Links {
						if l.Type == "chat" && strings.HasPrefix(l.ID, prefix) {
							blocks = append(blocks, b)
							seen[b.ID] = true
							break
						}
					}
				}
			}
		}
	} else {
		blocks, err = s.LettaBlocks.ListAll()
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if blocks == nil {
		blocks = []letta.Block{}
	}
	writeJSON(w, 200, blocks)
}

func (s *Server) createLettaBlock(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	var in struct {
		Label       string   `json:"label"`
		Description string   `json:"description"`
		Value       string   `json:"value"`
		Limit       int      `json:"limit"`
		ReadOnly    bool     `json:"read_only"`
		Hidden      bool     `json:"hidden"`
		Tags        []string `json:"tags"`
		ScopeType   string   `json:"scope_type"`
		ScopeID     string   `json:"scope_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.ScopeType == "" {
		in.ScopeType = "global"
	}
	if in.ScopeID == "" && in.ScopeType == "global" {
		in.ScopeID = "default"
	}
	b, err := s.LettaBlocks.CreateBy(letta.Block{
		Label:       in.Label,
		Description: in.Description,
		Value:       in.Value,
		Limit:       in.Limit,
		ReadOnly:    in.ReadOnly,
		Hidden:      in.Hidden,
		Tags:        in.Tags,
	}, in.ScopeType, in.ScopeID, "admin")
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
		BlockID: b.ID, Label: b.Label, Op: "admin_create", Summary: b.Value, EditedBy: "admin",
	})
	writeJSON(w, 200, b)
}

func (s *Server) updateLettaBlock(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	id := r.PathValue("id")
	var in letta.Block
	if !readJSON(w, r, &in) {
		return
	}
	b, err := s.LettaBlocks.UpdateAdmin(id, in, "admin")
	if err != nil {
		if errors.Is(err, letta.ErrBlockNotFound) {
			writeJSON(w, 404, map[string]any{"error": "block not found"})
			return
		}
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
		BlockID: b.ID, Label: b.Label, Op: "admin_update", Summary: b.Value, EditedBy: "admin",
	})
	writeJSON(w, 200, b)
}

func (s *Server) deleteLettaBlock(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	id := r.PathValue("id")
	if err := s.LettaBlocks.DeleteBy(id, "admin"); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) listDeletedLettaBlocks(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	blocks, err := s.LettaBlocks.ListDeleted()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, blocks)
}

func (s *Server) restoreLettaBlock(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	id := r.PathValue("id")
	b, err := s.LettaBlocks.Restore(id, "admin")
	if err != nil {
		if errors.Is(err, letta.ErrBlockNotFound) {
			writeJSON(w, 404, map[string]any{"error": "deleted block not found"})
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, b)
}

func (s *Server) listLettaBlockVersions(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	vers, err := s.LettaBlocks.ListVersions(r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, vers)
}

func (s *Server) rollbackLettaBlock(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	id := r.PathValue("id")
	var in struct {
		Version int `json:"version"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	b, err := s.LettaBlocks.Rollback(id, in.Version, "admin")
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
		BlockID: b.ID, Label: b.Label, Op: "admin_rollback",
		Summary: fmt.Sprintf("rollback to v%d", in.Version), EditedBy: "admin",
	})
	writeJSON(w, 200, b)
}

func (s *Server) linkLettaBlock(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	id := r.PathValue("id")
	var in letta.ScopeRef
	if !readJSON(w, r, &in) {
		return
	}
	if in.Type == "" || in.ID == "" {
		writeJSON(w, 400, map[string]any{"error": "scope_type and scope_id are required"})
		return
	}
	if err := s.LettaBlocks.Link(id, in.Type, in.ID); err != nil {
		writeErr(w, err)
		return
	}
	b, _ := s.LettaBlocks.GetByID(id)
	writeJSON(w, 200, b)
}

func (s *Server) unlinkLettaBlock(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	id := r.PathValue("id")
	st := strings.TrimSpace(r.URL.Query().Get("scope_type"))
	si := strings.TrimSpace(r.URL.Query().Get("scope_id"))
	if err := s.LettaBlocks.Unlink(id, st, si); err != nil {
		writeErr(w, err)
		return
	}
	b, _ := s.LettaBlocks.GetByID(id)
	writeJSON(w, 200, b)
}

func (s *Server) exportLettaMemFS(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	acctID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	var blocks []letta.Block
	if acctID != "" {
		blocks, _ = s.LettaBlocks.ListForScopes([]letta.ScopeRef{
			{Type: "account", ID: acctID},
			{Type: "global", ID: "default"},
		})
	} else {
		blocks, _ = s.LettaBlocks.ListAll()
	}
	writeJSON(w, 200, map[string]any{"files": letta.ExportMemFS(blocks)})
}

func (s *Server) listLettaEditLog(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.LettaBlocks.ListEditLog(strings.TrimSpace(r.URL.Query().Get("account_id")), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, list)
}

func (s *Server) listLettaFolders(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	list, err := s.LettaSources.ListFolders(strings.TrimSpace(r.URL.Query().Get("account_id")))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, list)
}

func (s *Server) createLettaFolder(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	var in struct {
		AccountID   string `json:"account_id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	f, err := s.LettaSources.CreateFolder(in.AccountID, in.Name, in.Description)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, f)
}

func (s *Server) deleteLettaFolder(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	if err := s.LettaSources.DeleteFolder(r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) listLettaFolderFiles(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	includeContent := r.URL.Query().Get("include_content") == "1"
	files, err := s.LettaSources.ListFiles(r.PathValue("id"), includeContent)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, files)
}

func (s *Server) importLettaFolderFile(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	folderID := r.PathValue("id")
	var in struct {
		Name     string `json:"name"`
		Content  string `json:"content"`
		MimeType string `json:"mime_type"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	var embedFn letta.EmbedFunc
	if s.Memory != nil {
		embedFn = func(ectx context.Context, texts []string) ([][]float32, string, error) {
			emb, _ := s.Memory.ResolveEmbedding()
			if emb == nil {
				return nil, "", nil
			}
			v, err := emb.Embed(ectx, texts)
			return v, emb.Name(), err
		}
	}
	ff, err := s.LettaSources.ImportFile(r.Context(), folderID, in.Name, in.Content, in.MimeType, embedFn)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, ff)
}

func (s *Server) deleteLettaFolderFile(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	if err := s.LettaSources.DeleteFile(r.PathValue("fileId")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) getLettaContextOverview(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	acctID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	chatID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("chat_id")), 10, 64)
	var model, persona, profileID string
	if acctID != "" {
		_ = s.Store.DB().QueryRow(`SELECT persona, model_profile_id FROM accounts WHERE id=?`, acctID).Scan(&persona, &profileID)
		if profileID != "" {
			_ = s.Store.DB().QueryRow(`SELECT model FROM model_profiles WHERE id=?`, profileID).Scan(&model)
		}
	}
	globalInstr := s.Store.GetSetting("global_instructions")
	sysPrompt := globalInstr + "\n" + persona
	var scopes []letta.ScopeRef
	if acctID != "" && chatID != 0 {
		scopes = append(scopes, letta.ScopeRef{Type: "chat", ID: fmt.Sprintf("%s:%d", acctID, chatID)})
	}
	if acctID != "" {
		scopes = append(scopes, letta.ScopeRef{Type: "account", ID: acctID})
	}
	scopes = append(scopes, letta.ScopeRef{Type: "global", ID: "default"})
	blocks, _ := s.LettaBlocks.ListForScopes(scopes)
	var sum string
	var upTo int64
	var histTexts []string
	if s.Memory != nil && acctID != "" && chatID != 0 {
		sum, upTo = s.Memory.GetSummary(acctID, chatID)
		if entries, err := s.Memory.After(acctID, chatID, upTo); err == nil {
			for _, e := range entries {
				histTexts = append(histTexts, e.Content)
			}
		}
	}
	var archivalCount int
	if acctID != "" {
		_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM memories WHERE account_id=? AND status='approved'`, acctID).Scan(&archivalCount)
	}
	folderFilesCount := s.LettaSources.CountFilesForAccount(acctID)
	overrideLimit := 0
	if v := strings.TrimSpace(s.Store.GetSetting("context_token_limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			overrideLimit = n
		}
	}
	// Estimate tool defs (~80 tokens per loaded tool)
	toolDefsTokens := len(tools.Catalog()) * 75
	ov := letta.ComputeContextOverviewWithLimit(model, overrideLimit, sysPrompt, blocks, sum, histTexts, toolDefsTokens, archivalCount, folderFilesCount)
	writeJSON(w, 200, ov)
}

func (s *Server) exportLettaAgentFile(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	acctID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	if acctID == "" {
		writeJSON(w, 400, map[string]any{"error": "account_id is required"})
		return
	}
	var name, persona string
	if err := s.Store.DB().QueryRow(`SELECT name, persona FROM accounts WHERE id=?`, acctID).Scan(&name, &persona); err != nil {
		writeJSON(w, 404, map[string]any{"error": "account not found"})
		return
	}
	blocks, _ := s.LettaBlocks.ListForScopes([]letta.ScopeRef{
		{Type: "account", ID: acctID},
		{Type: "global", ID: "default"},
	})
	rules, _ := s.LettaToolRules.Get(acctID)
	var skillNames []string
	var skillItems []letta.ExportedSkill
	if rows, err := s.Store.DB().Query(`SELECT name, summary, content, enabled FROM skills WHERE account_id=? ORDER BY name`, acctID); err == nil {
		for rows.Next() {
			var sk letta.ExportedSkill
			var en int
			if rows.Scan(&sk.Name, &sk.Summary, &sk.Content, &en) == nil {
				sk.Enabled = en != 0
				skillNames = append(skillNames, sk.Name)
				skillItems = append(skillItems, sk)
			}
		}
		rows.Close()
	}
	var mems []letta.ExportedMemory
	if rows, err := s.Store.DB().Query(`SELECT scope, content, tags_json FROM memories WHERE account_id=? AND status='approved' ORDER BY created_at`, acctID); err == nil {
		for rows.Next() {
			var m letta.ExportedMemory
			var tj string
			if rows.Scan(&m.Scope, &m.Content, &tj) == nil {
				_ = json.Unmarshal([]byte(tj), &m.Tags)
				mems = append(mems, m)
			}
		}
		rows.Close()
	}
	var folders []letta.ExportedFolder
	if flist, err := s.LettaSources.ListFolders(acctID); err == nil {
		for _, f := range flist {
			ef := letta.ExportedFolder{Name: f.Name, Description: f.Description}
			if files, ferr := s.LettaSources.ListFiles(f.ID, true); ferr == nil {
				for _, ff := range files {
					ef.Files = append(ef.Files, letta.ExportedFolderFile{Name: ff.Name, MimeType: ff.MimeType, Content: ff.Content})
				}
			}
			folders = append(folders, ef)
		}
	}
	stCfg := s.LettaSleepTime.Config()
	af := letta.AgentFile{
		Version:    letta.AgentFileVersion,
		Name:       name,
		Persona:    persona,
		Blocks:     blocks,
		ToolRules:  rules,
		Skills:     skillNames,
		SkillItems: skillItems,
		Memories:   mems,
		Folders:    folders,
		SleepTime:  &stCfg,
		ExportedAt: store.Now(),
	}
	data, err := letta.MarshalAgentFile(af)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".af"))
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

func (s *Server) importLettaAgentFile(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	acctID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	if acctID == "" {
		writeJSON(w, 400, map[string]any{"error": "account_id is required"})
		return
	}
	var af letta.AgentFile
	if !readJSON(w, r, &af) {
		return
	}
	if af.Version == "" || af.Name == "" {
		writeJSON(w, 400, map[string]any{"error": "invalid .af: missing version or name"})
		return
	}
	importedBlocks, importedMems, importedSkills, importedFolders := 0, 0, 0, 0
	if strings.TrimSpace(af.Persona) != "" {
		_, _ = s.Store.DB().Exec(`UPDATE accounts SET persona=?, updated_at=? WHERE id=?`, af.Persona, store.Now(), acctID)
		_ = s.LettaBlocks.SyncPersonaFromAccount(acctID, af.Persona, "agentfile_import")
	}
	for _, b := range af.Blocks {
		if existing, err := s.LettaBlocks.GetByLabel("account", acctID, b.Label); err == nil {
			if updated, uerr := s.LettaBlocks.UpdateAdmin(existing.ID, b, "agentfile_import"); uerr == nil && updated != nil {
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acctID, BlockID: updated.ID, Label: updated.Label,
					Op: "agentfile_import_block", Summary: updated.Value, EditedBy: "agentfile_import",
				})
				importedBlocks++
			}
		} else {
			b.ID = ""
			if created, cerr := s.LettaBlocks.CreateBy(b, "account", acctID, "agentfile_import"); cerr == nil && created != nil {
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acctID, BlockID: created.ID, Label: created.Label,
					Op: "agentfile_import_block", Summary: created.Value, EditedBy: "agentfile_import",
				})
				importedBlocks++
			}
		}
	}
	if len(af.ToolRules) > 0 {
		_ = s.LettaToolRules.Save(acctID, af.ToolRules)
	}
	for _, sk := range af.SkillItems {
		if strings.TrimSpace(sk.Name) == "" {
			continue
		}
		en := 0
		if sk.Enabled {
			en = 1
		}
		_, err := s.Store.DB().Exec(
			`INSERT INTO skills(id,account_id,name,summary,content,enabled,created_at) VALUES(?,?,?,?,?,?,?)`,
			secrets.NewID(), acctID, sk.Name, sk.Summary, sk.Content, en, store.Now(),
		)
		if err == nil {
			importedSkills++
		}
	}
	if s.Memory != nil {
		for _, m := range af.Memories {
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			scope := m.Scope
			if scope == "" {
				scope = "global"
			}
			if lt, merr := s.Memory.AddApprovedWithTags(acctID, scope, 0, m.Content, "agentfile_import", m.Tags); merr == nil {
				s.Memory.RecordMemoryVersion(lt, "agentfile_import", "agentfile_import")
				s.LettaBlocks.RecordEditLog(letta.EditLogEntry{
					AccountID: acctID, BlockID: lt.ID, Label: "archival",
					Op: "agentfile_import_memory", Summary: lt.Content, EditedBy: "agentfile_import",
				})
				s.Memory.EmbedMemoryAsync(lt.ID)
				importedMems++
			}
		}
	}
	for _, f := range af.Folders {
		if created, ferr := s.LettaSources.CreateFolder(acctID, f.Name, f.Description); ferr == nil {
			importedFolders++
			for _, ff := range f.Files {
				_, _ = s.LettaSources.ImportFile(r.Context(), created.ID, ff.Name, ff.Content, ff.MimeType, nil)
			}
		}
	}
	if af.SleepTime != nil {
		_ = s.LettaSleepTime.SaveConfig(*af.SleepTime)
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "blocks": importedBlocks, "memories": importedMems, "skills": importedSkills, "folders": importedFolders,
	})
}

func (s *Server) getLettaSleepTime(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	writeJSON(w, 200, s.LettaSleepTime.Config())
}

func (s *Server) listLettaSleepTimeStates(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	acctID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	states, err := s.LettaSleepTime.ListStates(acctID, 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, states)
}

func (s *Server) saveLettaSleepTime(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	var cfg letta.SleepTimeConfig
	if !readJSON(w, r, &cfg) {
		return
	}
	if err := s.LettaSleepTime.SaveConfig(cfg); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, s.LettaSleepTime.Config())
}

func (s *Server) runLettaSleepTime(w http.ResponseWriter, r *http.Request) {
	if s.TriggerSleepTime == nil {
		writeJSON(w, 503, map[string]any{"error": "sleep-time runner unavailable"})
		return
	}
	var in struct {
		AccountID string `json:"account_id"`
		ChatID    int64  `json:"chat_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.AccountID == "" || in.ChatID == 0 {
		writeJSON(w, 400, map[string]any{"error": "account_id and chat_id are required"})
		return
	}
	if err := s.TriggerSleepTime(r.Context(), in.AccountID, in.ChatID); err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) getLettaToolRules(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	acctID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	rules, err := s.LettaToolRules.Get(acctID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, rules)
}

func (s *Server) saveLettaToolRules(w http.ResponseWriter, r *http.Request) {
	s.ensureLettaStores()
	var in struct {
		AccountID string           `json:"account_id"`
		Rules     []letta.ToolRule `json:"rules"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.AccountID == "" {
		writeJSON(w, 400, map[string]any{"error": "account_id is required"})
		return
	}
	if err := s.LettaToolRules.Save(in.AccountID, in.Rules); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, in.Rules)
}
