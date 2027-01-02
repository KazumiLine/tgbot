package tgagent_test

// Docs structure tests (docs/design/README.md 文件紀律): guard the
// numbered design docs, index links, glossary terms and the rejected
// concepts ledger against silent rot. These check structure only;
// semantics are covered by design audit (docs/dispatcher-audit.md).
// Lives at the repo root so it does not depend on any package build.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// designDocs is the numbered series 000-008 (docs/design/README.md).
var designDocs = []string{
	"000-philosophy-and-principles.md",
	"001-domain-model.md",
	"002-authorization.md",
	"003-execution.md",
	"004-memory-and-context.md",
	"005-security-boundaries.md",
	"006-admin-attention-and-stages.md",
	"007-deployment-and-switches.md",
	"008-rejected-concepts.md",
}

func TestDesignDocsExistAndNonEmpty(t *testing.T) {
	for _, name := range designDocs {
		rel := filepath.Join("docs", "design", name)
		content := readRepoFile(t, rel)
		if len(strings.TrimSpace(content)) < 500 {
			t.Errorf("%s suspiciously short (%d bytes)", rel, len(content))
		}
		num := name[:3]
		if !strings.Contains(content, "# "+num+" ") {
			t.Errorf("%s missing title '# %s ...'", rel, num)
		}
	}
}

func TestDesignIndexLinksAllDocs(t *testing.T) {
	index := readRepoFile(t, filepath.Join("docs", "design", "README.md"))
	for _, name := range designDocs {
		if !strings.Contains(index, "]("+name+")") {
			t.Errorf("docs/design/README.md does not link %s", name)
		}
	}
	for _, marker := range []string{"已實作", "本次補", "延後"} {
		if !strings.Contains(index, marker) {
			t.Errorf("docs/design/README.md difference ledger missing marker %q", marker)
		}
	}
}

func TestGlossaryHasDesignTerms(t *testing.T) {
	glossary := readRepoFile(t, "GLOSSARY.md")
	terms := []string{
		"Source", "Trigger", "Eval", "Ticket", "Mandate", "Assignment",
		"Subscription", "Policy", "Admission", "Strength", "Observe",
		"Attention", "Stage", "Handback",
	}
	for _, term := range terms {
		if !strings.Contains(glossary, "**"+term) {
			t.Errorf("GLOSSARY.md missing term %q", term)
		}
	}
	entries := len(regexp.MustCompile(`(?m)^\*\*[^*\n]+\*\*:`).FindAllString(glossary, -1))
	avoids := strings.Count(glossary, "_Avoid_:")
	if avoids < entries {
		t.Errorf("GLOSSARY.md: %d entries but only %d _Avoid_ lines", entries, avoids)
	}
}

func TestRejectedConceptsNonEmpty(t *testing.T) {
	content := readRepoFile(t, filepath.Join("docs", "design", "008-rejected-concepts.md"))
	rows := regexp.MustCompile(`(?m)^\| \d+ \|`).FindAllString(content, -1)
	if len(rows) < 10 {
		t.Errorf("008 rejected concepts ledger has %d rows, want >= 10", len(rows))
	}
}

func TestAuthorizationDocHasAdmissionTable(t *testing.T) {
	content := readRepoFile(t, filepath.Join("docs", "design", "002-authorization.md"))
	for _, kw := range []string{
		"admission table", "explicit", "inferred", "ignore",
		"operator", "accepted", "bot", "webhook",
		"Policy", "Mandate", "revalidation", "observe",
	} {
		if !strings.Contains(strings.ToLower(content), strings.ToLower(kw)) {
			t.Errorf("002-authorization.md missing keyword %q", kw)
		}
	}
}
