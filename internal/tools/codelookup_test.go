package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/core"
)

func TestCodeLookupTool(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "internal/admin/betting_operator.go")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(`package admin
func (a *API) m() {
	mux.HandleFunc("POST /api/v1/admin/betting-operators", a.handleCreateBettingOperator)
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var spec *Spec
	for _, s := range Catalog() {
		if s.Name == "code_lookup" {
			s := s
			spec = &s
		}
	}
	if spec == nil {
		t.Fatal("code_lookup not in catalog")
	}
	if !spec.ReadOnly {
		t.Error("code_lookup should be read-only")
	}
	found := false
	for _, n := range fullAccessCoreToolNames {
		found = found || n == "code_lookup"
	}
	if !found {
		t.Error("code_lookup not in fullAccessCoreToolNames")
	}
	args, _ := json.Marshal(map[string]string{"query": "電投手在哪裡開設"})
	out, err := Execute(context.Background(), &Deps{Workspace: root}, core.ToolContext{AccountID: "a", Initiator: "operator", FullAccess: true}, *spec, args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "POST /api/v1/admin/betting-operators") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}
