package memory

import (
	"regexp"
	"strings"
)

type secretRule struct {
	re          *regexp.Regexp
	replacement string
}

var (
	// Multi-line PEM private key blocks.
	pemPrivateKeyRe = regexp.MustCompile("(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----")

	// URL / DSN embedded credentials: keep scheme, user, host; mask password only.
	dsnPasswordRe = regexp.MustCompile("(?i)\\b((?:postgres(?:ql)?|mysql|mariadb|redis|rediss|mongodb(?:\\+srv)?|amqp|amqps|https?)://[^/\\s:@]+):([^/\\s@]+)@")

	// Common API keys & tokens (ordered from most specific to more general).
	secretRules = []secretRule{
		{regexp.MustCompile("\\bsk-ant-[A-Za-z0-9_-]{20,}\\b"), "[REDACTED:ANTHROPIC_KEY]"},
		{regexp.MustCompile("\\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}\\b"), "[REDACTED:OPENAI_KEY]"},
		{regexp.MustCompile("\\bAIza[0-9A-Za-z_-]{33,}\\b"), "[REDACTED:GOOGLE_API_KEY]"},
		{regexp.MustCompile("\\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}\\b"), "[REDACTED:GITHUB_TOKEN]"},
		{regexp.MustCompile("\\bgithub_pat_[A-Za-z0-9_]{22,}\\b"), "[REDACTED:GITHUB_TOKEN]"},
		{regexp.MustCompile("\\bglpat-[A-Za-z0-9_-]{20,}\\b"), "[REDACTED:GITLAB_TOKEN]"},
		{regexp.MustCompile("\\bxox[baprs]-[A-Za-z0-9-]{10,}\\b"), "[REDACTED:SLACK_TOKEN]"},
		{regexp.MustCompile("\\bxapp-\\d-[A-Za-z0-9-]{10,}\\b"), "[REDACTED:SLACK_TOKEN]"},
		{regexp.MustCompile("\\b\\d{8,10}:[A-Za-z0-9_-]{35}\\b"), "[REDACTED:TELEGRAM_TOKEN]"},
		{regexp.MustCompile("\\b(?:AKIA|ASIA)[0-9A-Z]{16}\\b"), "[REDACTED:AWS_KEY]"},
		{regexp.MustCompile("(?i)\\b(Bearer\\s+)[A-Za-z0-9._~+/-]{20,}=*"), "$" + "{1}[REDACTED:BEARER_TOKEN]"},
	}

	// Explicit password labels: 「密碼：xxx」, 「密碼是 xxx」, "password: xxx".
	passwordLabelRe = regexp.MustCompile(`(?i)((?:密碼|密碼是|password|passwd|pwd)\s*(?:[:：=]|是|為)\s*)([^\s，。；;,、）)\x60]+)`)

	// Account / password pairs written as 「測試帳號：`user` / `pass`」.
	accountPairRe = regexp.MustCompile(`((?:帳號|帐号|賬號|帳戶|賬戶|測試|测试|account|login|登入)[^\n\x60/]{0,12}\x60?([A-Za-z0-9_.@\-]{2,})\x60?\s*/\s*\x60?)([^\s\x60，。；;,、]+)(\x60?)`)

	// Candidate payment card numbers: grouped with consistent space/dash or 13-19 consecutive digits,
	// bounded by non-alphanumeric / non-dot / non-dash / non-underscore characters so IDs, IPs, and negative numbers are skipped.
	cardCandidateRe = regexp.MustCompile("(^|[^0-9A-Za-z_.-])((?:\\d{4}[ -]){2,4}\\d{1,4}|\\d{4}[ -]\\d{6}[ -]\\d{5}|\\d{13,19})($|[^0-9A-Za-z_.-])")
)

// RedactSecrets deterministically scrubs common API keys, tokens, PEM private
// keys, URL/DSN embedded passwords, and Luhn-valid payment card numbers from
// text before it is persisted to memory.
func RedactSecrets(text string) (string, bool) {
	if text == "" {
		return text, false
	}
	out := text

	// 1. PEM private keys.
	out = pemPrivateKeyRe.ReplaceAllString(out, "[REDACTED:PRIVATE_KEY]")

	// 2. DSN / URL passwords (skip if already redacted for idempotency).
	out = dsnPasswordRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := dsnPasswordRe.FindStringSubmatch(m)
		if len(sub) < 3 || sub[2] == "[REDACTED:PASSWORD]" {
			return m
		}
		return sub[1] + ":[REDACTED:PASSWORD]@"
	})

	// 3. API keys and bearer tokens.
	for _, r := range secretRules {
		out = r.re.ReplaceAllString(out, r.replacement)
	}

	// 4. Luhn-validated payment card numbers.
	out = redactCards(out)

	// 5. Labelled passwords and account/password pairs.
	out = passwordLabelRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := passwordLabelRe.FindStringSubmatch(m)
		if len(sub) < 3 || strings.HasPrefix(sub[2], "[REDACTED") || !looksLikeCredential(sub[2]) {
			return m
		}
		return sub[1] + "[REDACTED:PASSWORD]"
	})
	out = accountPairRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := accountPairRe.FindStringSubmatch(m)
		if len(sub) < 5 || strings.HasPrefix(sub[3], "[REDACTED") {
			return m
		}
		return sub[1] + "[REDACTED:PASSWORD]" + sub[4]
	})

	return out, out != text
}

func redactCards(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for pos < len(s) {
		loc := cardCandidateRe.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			b.WriteString(s[pos:])
			break
		}
		candStart := pos + loc[4]
		candEnd := pos + loc[5]
		cand := s[candStart:candEnd]
		if isPaymentCard(cand) {
			b.WriteString(s[pos:candStart])
			b.WriteString("[REDACTED:CARD_NUMBER]")
			pos = candEnd
		} else {
			b.WriteString(s[pos:candEnd])
			pos = candEnd
		}
	}
	return b.String()
}

func isPaymentCard(candidate string) bool {
	hasDash := strings.Contains(candidate, "-")
	hasSpace := strings.Contains(candidate, " ")
	if hasDash && hasSpace {
		return false
	}
	var digits strings.Builder
	digits.Grow(len(candidate))
	for i := 0; i < len(candidate); i++ {
		c := candidate[i]
		if c >= '0' && c <= '9' {
			digits.WriteByte(c)
		}
	}
	d := digits.String()
	n := len(d)
	if n < 13 || n > 19 {
		return false
	}
	if !matchesCardIIN(d) {
		return false
	}
	return luhnValid(d)
}

func matchesCardIIN(d string) bool {
	n := len(d)
	switch {
	case d[0] == '4' && (n == 13 || n == 16 || n == 19):
		return true
	case n == 16 && len(d) >= 2 && d[:2] >= "51" && d[:2] <= "55":
		return true
	case n == 16 && len(d) >= 4 && d[:4] >= "2221" && d[:4] <= "2720":
		return true
	case n == 15 && (strings.HasPrefix(d, "34") || strings.HasPrefix(d, "37")):
		return true
	case (n == 16 || n == 19) && (strings.HasPrefix(d, "6011") || strings.HasPrefix(d, "65") || (len(d) >= 3 && d[:3] >= "644" && d[:3] <= "649")):
		return true
	case n >= 16 && n <= 19 && len(d) >= 4 && d[:4] >= "3528" && d[:4] <= "3589":
		return true
	case n >= 16 && n <= 19 && strings.HasPrefix(d, "62"):
		return true
	case n >= 14 && n <= 16 && (strings.HasPrefix(d, "36") || strings.HasPrefix(d, "38") || (len(d) >= 3 && d[:3] >= "300" && d[:3] <= "305")):
		return true
	default:
		return false
	}
}

func luhnValid(digits string) bool {
	sum := 0
	alt := false
	for i := len(digits) - 1; i >= 0; i-- {
		v := int(digits[i] - '0')
		if v < 0 || v > 9 {
			return false
		}
		if alt {
			v *= 2
			if v > 9 {
				v -= 9
			}
		}
		sum += v
		alt = !alt
	}
	return sum%10 == 0
}

// looksLikeCredential avoids redacting ordinary words after 「密碼」 such as
// 「密碼規則」: a credential contains ASCII letters or digits.
func looksLikeCredential(v string) bool {
	for _, c := range v {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return true
		}
	}
	return false
}
