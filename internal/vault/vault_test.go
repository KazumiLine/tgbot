package vault

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

func newSvc(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "v.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, _ := secrets.NewBox([]byte("test-master-key-material-0123456789"))
	return New(st, box), dir
}

func sp(s string) *string { return &s }

func TestMatchDomain(t *testing.T) {
	cases := []struct {
		page, allowed string
		want          bool
	}{
		{"https://eastx.ai/login", "eastx.ai", true},
		{"https://eastx.ai", "eastx.ai", true},
		{"https://EASTX.AI/x", "eastx.ai", true},
		{"https://app.eastx.ai/login", "eastx.ai", true},
		{"https://a.b.eastx.ai/", "eastx.ai", true},
		{"https://eastx.ai:8443/login", "eastx.ai", true},
		{"https://eastx.ai./", "eastx.ai", true},
		{"https://admin.ogjpoh.cn/", "https://admin.ogjpoh.cn/login", true},
		{"http://localhost:3000/login", "localhost", true},
		{"http://127.0.0.1:8080/", "127.0.0.1", true},
		{"https://eastx.ai/", "app.eastx.ai", false},
		{"https://evil-eastx.ai/", "eastx.ai", false},
		{"https://eastx.ai.evil.com/", "eastx.ai", false},
		{"https://noteastx.ai/", "eastx.ai", false},
		{"https://eastx.ai.evil.com.eastx.ai.attacker.io/", "eastx.ai", false},
		{"https://evil.com/?next=eastx.ai", "eastx.ai", false},
		{"https://evil.com/#eastx.ai", "eastx.ai", false},
		{"https://eastx.ai@evil.com/", "eastx.ai", false},
		{"https://evil.com/eastx.ai", "eastx.ai", false},
		{"javascript:alert(1)", "eastx.ai", false},
		{"javascript://eastx.ai/%0aalert(1)", "eastx.ai", false},
		{"data:text/html,<h1>eastx.ai</h1>", "eastx.ai", false},
		{"file:///etc/passwd", "eastx.ai", false},
		{"about:blank", "eastx.ai", false},
		{"chrome-error://chromewebdata/", "eastx.ai", false},
		{"eastx.ai/login", "eastx.ai", false},
		{"", "eastx.ai", false},
		{"https://", "eastx.ai", false},
		{"https://eastx.ai/", "", false},
		{"http://localhost.evil.com/", "localhost", false},
	}
	for _, c := range cases {
		_, ok := MatchDomain(c.page, c.allowed)
		if ok != c.want {
			t.Errorf("MatchDomain(%q,%q)=%v want %v", c.page, c.allowed, ok, c.want)
		}
	}
	if h, _ := MatchDomain("https://evil-eastx.ai/", "eastx.ai"); h != "evil-eastx.ai" {
		t.Errorf("host=%q", h)
	}
}

func TestNormalizeDomain(t *testing.T) {
	for in, want := range map[string]string{
		"https://EastX.AI/login?x=1": "eastx.ai",
		"eastx.ai:443":               "eastx.ai",
		"  EASTX.AI ":                "eastx.ai",
		"http://admin.ogjpoh.cn/":    "admin.ogjpoh.cn",
		"//eastx.ai/path":            "eastx.ai",
	} {
		got, err := NormalizeDomain(in)
		if err != nil || got != want {
			t.Errorf("NormalizeDomain(%q)=%q,%v want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "javascript:alert(1)", "file:///x", "https://"} {
		if _, err := NormalizeDomain(in); err == nil {
			t.Errorf("NormalizeDomain(%q) should fail", in)
		}
	}
}

func TestGenerateTOTPRFC6238(t *testing.T) {
	// RFC 6238 Appendix B, SHA-1 seed "12345678901234567890" (8 digits);
	// 6-digit codes are the last 6 digits.
	const seed = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	for _, c := range []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	} {
		got, err := GenerateTOTP(seed, time.Unix(c.unix, 0))
		if err != nil || got != c.want {
			t.Errorf("TOTP(%d)=%q,%v want %q", c.unix, got, err, c.want)
		}
	}
	for _, variant := range []string{"gezd gnbv gy3t qojq gezd gnbv gy3t qojq", "GEZD-GNBV-GY3T-QOJQ-GEZD-GNBV-GY3T-QOJQ", seed + "======"} {
		if got, err := GenerateTOTP(variant, time.Unix(59, 0)); err != nil || got != "287082" {
			t.Errorf("variant %q => %q %v", variant, got, err)
		}
	}
	if _, err := GenerateTOTP("not base32 0189!", time.Now()); err == nil {
		t.Error("invalid base32 accepted")
	}
}

func TestEncryptionAtRestAndUpdates(t *testing.T) {
	s, dir := newSvc(t)
	const pw = "Sup3rSecret-PW-xyz"
	const totp = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	c, err := s.Create(Input{Label: sp("EastX.AI"), Domain: sp("https://EastX.AI/en/login"), Username: sp("me@example.com"),
		Password: sp(pw), TOTPSecret: sp(totp), Notes: sp("n")})
	if err != nil {
		t.Fatal(err)
	}
	if c.Domain != "eastx.ai" || !c.HasPassword || !c.HasTOTP {
		t.Fatalf("created=%+v", c)
	}
	var pwEnc, totpEnc string
	_ = s.st.DB().QueryRow("SELECT password_enc, totp_secret_enc FROM vault_credentials WHERE id=?", c.ID).Scan(&pwEnc, &totpEnc)
	if pwEnc == "" || pwEnc == pw || totpEnc == totp || strings.Contains(pwEnc, pw) {
		t.Fatalf("not encrypted: %q %q", pwEnc, totpEnc)
	}
	// checkpoint WAL so the main db file has the rows, then scan all db files
	_, _ = s.st.DB().Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	files, _ := filepath.Glob(filepath.Join(dir, "v.db*"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if bytes.Contains(b, []byte(pw)) || bytes.Contains(b, []byte(totp)) {
			t.Errorf("plaintext secret found in %s", f)
		}
	}
	if v, dom, err := s.SecretFor(c.ID, "any", "password", time.Now()); err != nil || v != pw || dom != "eastx.ai" {
		t.Fatalf("decrypt password: %q %q %v", v, dom, err)
	}
	if v, _, err := s.SecretFor(c.ID, "any", "totp", time.Unix(59, 0)); err != nil || v != "287082" {
		t.Fatalf("totp: %q %v", v, err)
	}

	// update without password/totp keeps them
	u, err := s.Update(c.ID, Input{Label: sp("EastX renamed"), Password: sp(""), TOTPSecret: sp("")})
	if err != nil || u.Label != "EastX renamed" || !u.HasPassword || !u.HasTOTP {
		t.Fatalf("update preserve: %+v %v", u, err)
	}
	if v, _, _ := s.SecretFor(c.ID, "", "password", time.Now()); v != pw {
		t.Fatalf("password changed: %q", v)
	}
	// update password
	if _, err := s.Update(c.ID, Input{Password: sp("NewPW-123")}); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.SecretFor(c.ID, "", "password", time.Now()); v != "NewPW-123" {
		t.Fatalf("password not updated: %q", v)
	}
	// clear totp
	u, err = s.Update(c.ID, Input{ClearTOTP: true})
	if err != nil || u.HasTOTP {
		t.Fatalf("clear totp: %+v %v", u, err)
	}
	if _, err := s.Update(c.ID, Input{TOTPSecret: sp("!!!bad")}); err == nil {
		t.Fatal("invalid totp accepted")
	}
	if err := s.Delete(c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(c.ID); err != ErrNotFound {
		t.Fatalf("delete missing: %v", err)
	}
}

func TestAccountScoping(t *testing.T) {
	s, _ := newSvc(t)
	shared, _ := s.Create(Input{Domain: sp("shared.example"), Password: sp("a")})
	a1, _ := s.Create(Input{AccountID: sp("a1"), Domain: sp("a1.example"), Password: sp("b")})
	a2, _ := s.Create(Input{AccountID: sp("a2"), Domain: sp("a2.example"), Password: sp("c")})
	l, err := s.List("a1", false, "", "")
	if err != nil || len(l) != 2 {
		t.Fatalf("a1 list: %+v %v", l, err)
	}
	if all, _ := s.List("", true, "", ""); len(all) != 3 {
		t.Fatalf("admin list: %d", len(all))
	}
	if _, err := s.GetForAccount(a2.ID, "a1"); err != ErrNotFound {
		t.Fatalf("a1 sees a2 credential: %v", err)
	}
	if _, _, err := s.SecretFor(a2.ID, "a1", "password", time.Now()); err != ErrNotFound {
		t.Fatalf("a1 decrypts a2 credential: %v", err)
	}
	if _, err := s.GetForAccount(shared.ID, "a1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetForAccount(a1.ID, "a1"); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.List("a1", false, "", "https://login.a1.example/x"); len(l) != 1 || l[0].ID != a1.ID {
		t.Fatalf("domain filter: %+v", l)
	}
}
