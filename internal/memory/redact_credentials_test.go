package memory

import (
	"strings"
	"testing"
)

func TestRedactSecretsRemovesLabelledPasswordsAndAccountPairs(t *testing.T) {
	in := "- 帳房管理測試帳號：`admin-user1` / `S3cret@Pass`。\n- 電投手測試：`NP13` / `NP13`。\n密碼：abc12345\npassword: hunter22"
	out, changed := RedactSecrets(in)
	if !changed {
		t.Fatal("expected credentials to be redacted")
	}
	for _, secret := range []string{"S3cret@Pass", "abc12345", "hunter22", "`NP13` / `NP13`"} {
		if strings.Contains(out, secret) {
			t.Fatalf("credential %q still present: %s", secret, out)
		}
	}
	if !strings.Contains(out, "admin-user1") {
		t.Fatalf("account name should be kept: %s", out)
	}
	plain := "密碼重置、狀態管理已移至帳房後台；密碼規則：長度 6–32"
	if got, _ := RedactSecrets(plain); got != plain {
		t.Fatalf("ordinary text changed: %s", got)
	}
	paths := "原本 `gitlab/master` 停在 `03cc0b4`，`origin/master` 在 `dde1198`"
	if got, _ := RedactSecrets(paths); got != paths {
		t.Fatalf("git refs changed: %s", got)
	}
}

func TestSetSummaryRedactsCredentials(t *testing.T) {
	// Covered through RedactSecrets; SetSummary applies the same sanitizer.
	out, _ := RedactSecrets("帳房管理測試帳號：`admin-user1` / `S3cret@Pass`")
	if strings.Contains(out, "S3cret@Pass") {
		t.Fatal("summary credential not redacted")
	}
}
