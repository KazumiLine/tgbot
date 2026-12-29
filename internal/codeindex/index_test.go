package codeindex

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) string {
	root := t.TempDir()
	write(t, root, "internal/admin/betting_operator.go", `package admin

type BettingOperator struct{}

func (a *API) mountBettingOperators(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/admin/betting-operators", a.require("betting_operator", "read", platformRootOnly(a.handleListBettingOperators)))
	mux.HandleFunc("POST /api/v1/admin/betting-operators", a.require("betting_operator", "write", platformRootOnly(a.handleCreateBettingOperator)))
}

func (a *API) handleCreateBettingOperator() {}
`)
	write(t, root, "internal/admin/betting_operator_http_test.go", "package admin\nfunc TestIgnored() {}\n")
	write(t, root, "internal/admin/client/dist/app.js", `const nav = [
  { id: "sub-accounts", label: "子账号管理", perm: "sub_account:read" },
  { id: "betting-operators", label: "电投手列表", perm: "betting_operator:read" },
];
fetch("/api/v1/admin/betting-operators");
`)
	write(t, root, "internal/admin/telebetclient/frontend/src/views/butler/SessionList.vue", "<template>電投手打賞</template>\n")
	write(t, root, "internal/ledger/migrate/051_betting_operators.sql", "CREATE TABLE IF NOT EXISTS betting_operators (\n id TEXT\n);\nALTER TABLE betting_operator_tables ADD COLUMN x INT;\n")
	write(t, root, "node_modules/x/skip.go", "package x\nfunc SkippedNodeModules() {}\n")
	return root
}

func TestBuildExtractsRoutesSymbolsUIAndTables(t *testing.T) {
	idx, err := Build(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	has := func(k Kind, name, file string) bool {
		for _, e := range idx.Entries {
			if e.Kind == k && e.Name == name && e.File == file {
				return true
			}
		}
		return false
	}
	if !has(KindRoute, "POST /api/v1/admin/betting-operators", "internal/admin/betting_operator.go") {
		t.Error("missing POST betting-operators route")
	}
	for _, e := range idx.Entries {
		if e.Kind == KindRoute && e.Name == "POST /api/v1/admin/betting-operators" && e.Info != "handleCreateBettingOperator" {
			t.Errorf("handler=%q", e.Info)
		}
		if strings.Contains(e.Name, "SkippedNodeModules") || strings.Contains(e.File, "node_modules") {
			t.Errorf("node_modules indexed: %+v", e)
		}
		if strings.HasSuffix(e.File, "_test.go") {
			t.Errorf("test file indexed: %+v", e)
		}
	}
	if !has(KindSymbol, "API.handleCreateBettingOperator", "internal/admin/betting_operator.go") {
		t.Error("missing handler symbol")
	}
	if !has(KindUI, "电投手列表", "internal/admin/client/dist/app.js") {
		t.Error("missing simplified admin menu label")
	}
	if !has(KindTable, "betting_operators", "internal/ledger/migrate/051_betting_operators.sql") {
		t.Error("missing CREATE TABLE")
	}
	if !has(KindTable, "betting_operator_tables", "internal/ledger/migrate/051_betting_operators.sql") {
		t.Error("missing ALTER TABLE")
	}
}

func TestTraditionalQueryFindsSimplifiedMenu(t *testing.T) {
	idx, err := Build(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	out := idx.Query("電投手的帳密要在哪裡開設跟管理", "")
	for _, want := range []string{
		"internal/admin/betting_operator.go",
		"POST /api/v1/admin/betting-operators",
		"电投手列表",
		"internal/admin/client/dist/app.js",
		"051_betting_operators.sql",
		"## Routes / APIs", "## Admin UI / Frontend Pages", "## DB Tables / Migrations", "## Go Symbols / Handlers",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result missing %q:\n%s", want, out)
		}
	}
	if scoped := idx.Query("電投手", "tables"); strings.Contains(scoped, "## Routes") || !strings.Contains(scoped, "betting_operators") {
		t.Errorf("scope filter failed:\n%s", scoped)
	}
}

func TestCacheHitOnSameHeadAndRebuildOnNewCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := fixture(t)
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "one")
	a, hit, err := Get(root)
	if err != nil || hit {
		t.Fatalf("first Get hit=%v err=%v", hit, err)
	}
	b, hit, err := Get(root)
	if err != nil || !hit || a != b {
		t.Fatalf("second Get should hit cache: hit=%v err=%v", hit, err)
	}
	write(t, root, "internal/admin/extra.go", "package admin\nfunc ExtraThing() {}\n")
	git("add", ".")
	git("commit", "-q", "-m", "two")
	c, hit, err := Get(root)
	if err != nil || hit || c == a {
		t.Fatalf("new HEAD should rebuild: hit=%v err=%v", hit, err)
	}
	if c.Head == a.Head {
		t.Fatal("head unchanged")
	}
}

func TestNonGitFallback(t *testing.T) {
	root := fixture(t)
	idx, _, err := Get(root)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Head != "" || len(idx.Entries) == 0 {
		t.Fatalf("unexpected non-git index: head=%q entries=%d", idx.Head, len(idx.Entries))
	}
}
