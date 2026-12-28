package memory

import (
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/store"
)

func TestRedactSecretsCases(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantSub   string
		forbidSub string
	}{
		{
			name:      "openai key",
			in:        "使用 OpenAI key " + "sk-proj-" + "abcdefghijklmnopqrstuvwxyz123456 呼叫 API",
			wantSub:   "[REDACTED:OPENAI_KEY]",
			forbidSub: "sk-proj-",
		},
		{
			name:      "anthropic key",
			in:        "Anthropic key: " + "sk-ant-" + "api03-abcdefghijklmnopqrstuvwxyz1234567890",
			wantSub:   "[REDACTED:ANTHROPIC_KEY]",
			forbidSub: "sk-ant-",
		},
		{
			name:      "google api key",
			in:        "Gemini key " + "AIza" + "SyB1234567890abcdefghijklmnopqrstuvwx",
			wantSub:   "[REDACTED:GOOGLE_API_KEY]",
			forbidSub: "AIzaSy",
		},
		{
			name:      "github ghp token",
			in:        "token " + "ghp_" + "1234567890abcdefghijklmnopqrstuvwxyz",
			wantSub:   "[REDACTED:GITHUB_TOKEN]",
			forbidSub: "ghp_",
		},
		{
			name:      "github fine-grained pat",
			in:        "pat " + "github_pat_" + "11ABCDEFG_1234567890abcdefghijklmno",
			wantSub:   "[REDACTED:GITHUB_TOKEN]",
			forbidSub: "github_pat_",
		},
		{
			name:      "gitlab pat",
			in:        "gitlab " + "glpat-" + "abcdefghijklmnopqrstuvwx",
			wantSub:   "[REDACTED:GITLAB_TOKEN]",
			forbidSub: "glpat-",
		},
		{
			name:      "slack bot token",
			in:        "slack " + "xoxb-" + "1234567890-1234567890-abcdefghijklmno",
			wantSub:   "[REDACTED:SLACK_TOKEN]",
			forbidSub: "xoxb-",
		},
		{
			name:      "telegram bot token",
			in:        "bot token " + "123456789:" + "AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw1",
			wantSub:   "[REDACTED:TELEGRAM_TOKEN]",
			forbidSub: "AAHdqTcv",
		},
		{
			name:      "aws access key",
			in:        "aws " + "AKIA" + "IOSFODNN7EXAMPLE",
			wantSub:   "[REDACTED:AWS_KEY]",
			forbidSub: "AKIAIOSFODNN7EXAMPLE",
		},
		{
			name:      "bearer header",
			in:        "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abc.def",
			wantSub:   "Bearer [REDACTED:BEARER_TOKEN]",
			forbidSub: "eyJhbGci",
		},
		{
			name:      "pem private key",
			in:        "key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA12345\n-----END RSA PRIVATE KEY-----\ndone",
			wantSub:   "[REDACTED:PRIVATE_KEY]",
			forbidSub: "MIIEpAIBAAKCAQEA12345",
		},
		{
			name:      "postgres dsn password",
			in:        "DB is postgres://admin:Sup3rS3cret!@db.internal:5432/prod?sslmode=disable",
			wantSub:   "postgres://admin:[REDACTED:PASSWORD]@db.internal:5432/prod",
			forbidSub: "Sup3rS3cret!",
		},
		{
			name:      "redis dsn password",
			in:        "redis://default:myredispass@10.0.0.5:6379/0",
			wantSub:   "redis://default:[REDACTED:PASSWORD]@10.0.0.5:6379/0",
			forbidSub: "myredispass",
		},
		{
			name:      "https basic auth password",
			in:        "https://deploy:tok_secret_99@git.example.com/repo.git",
			wantSub:   "https://deploy:[REDACTED:PASSWORD]@git.example.com/repo.git",
			forbidSub: "tok_secret_99",
		},
		{
			name:      "luhn valid visa grouped dashes",
			in:        "信用卡號 4532-0151-1283-0366 用於扣款",
			wantSub:   "[REDACTED:CARD_NUMBER]",
			forbidSub: "4532-0151",
		},
		{
			name:      "luhn valid visa ungrouped",
			in:        "card 4532015112830366",
			wantSub:   "[REDACTED:CARD_NUMBER]",
			forbidSub: "4532015112830366",
		},
		{
			name:      "luhn valid amex grouped spaces",
			in:        "amex 3782 822463 10005",
			wantSub:   "[REDACTED:CARD_NUMBER]",
			forbidSub: "3782 822463",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := RedactSecrets(tc.in)
			if !changed {
				t.Fatalf("expected changed=true for %q", tc.in)
			}
			if !strings.Contains(out, tc.wantSub) {
				t.Fatalf("expected %q in output, got %q", tc.wantSub, out)
			}
			if strings.Contains(out, tc.forbidSub) {
				t.Fatalf("secret %q leaked in output %q", tc.forbidSub, out)
			}
			// Idempotency check.
			out2, changed2 := RedactSecrets(out)
			if changed2 || out2 != out {
				t.Fatalf("not idempotent: second pass changed=%v out=%q", changed2, out2)
			}
		})
	}
}

func TestRedactSecretsNoFalsePositives(t *testing.T) {
	safeInputs := []string{
		"台灣手機 0912-345-678 與 0987654321，市話 02-2345-6789",
		"Telegram 群組 ID -5147910407、超級群組 -1001987654321、操作者 7818297399",
		"正式機 IP 64.176.56.228，本機 127.0.0.1:8787",
		"最新 commit 0ba27df 與完整 SHA 0ba27df1234567890abcdef1234567890abcdef1",
		"Unix 毫秒時間戳 1735365900000",
		"Luhn 校驗失敗的假卡號 4532-0151-1283-0367",
		"一般網址 https://agent.kzm.pw/ops 與 postgres://db.internal:5432/app",
	}
	for _, in := range safeInputs {
		out, changed := RedactSecrets(in)
		if changed || out != in {
			t.Fatalf("false positive redaction on %q -> %q", in, out)
		}
	}
}

func TestMemoryServiceRedactsOnProposeAndReplace(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := New(st)

	lt, err := svc.Propose("a1", "private", 7, "部署用 key " + "ghp_" + "1234567890abcdefghijklmnopqrstuvwxyz", "test")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lt.Content, "ghp_") || !strings.Contains(lt.Content, "[REDACTED:GITHUB_TOKEN]") {
		t.Fatalf("Propose did not redact secret: %q", lt.Content)
	}
	got, err := svc.Get(lt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.Content, "ghp_") {
		t.Fatalf("DB stored raw secret: %q", got.Content)
	}

	lt2, err := svc.ProposeReplacing("a1", "private", 7, "新資料庫 postgres://root:SecretPass99@10.0.0.1:5432/db", "test", lt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lt2.Content, "SecretPass99") || !strings.Contains(lt2.Content, "[REDACTED:PASSWORD]") {
		t.Fatalf("ProposeReplacing did not redact DSN password: %q", lt2.Content)
	}
}
