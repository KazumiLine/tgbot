package vault

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// NormalizeDomain turns user input ("https://EastX.AI/login",
// "eastx.ai:443", "EASTX.AI") into a lowercase bare host.
func NormalizeDomain(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("domain is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + strings.TrimPrefix(s, "//")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid domain %q", raw)
	}
	if sc := strings.ToLower(u.Scheme); sc != "https" && sc != "http" {
		return "", fmt.Errorf("invalid domain %q: only http(s) URLs or bare hosts are allowed", raw)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || strings.ContainsAny(host, " /\\@?#") {
		return "", fmt.Errorf("invalid domain %q", raw)
	}
	return host, nil
}

// MatchDomain reports whether the page at pageURL belongs to
// allowedDomain: the page must be http(s) with a non-empty host,
// and the host must equal allowedDomain or be a subdomain of it
// (suffix "."+allowedDomain). Look-alikes such as evil-eastx.ai or
// eastx.ai.evil.com, non-http schemes and invalid URLs are rejected.
func MatchDomain(pageURL, allowedDomain string) (host string, ok bool) {
	allowed, err := NormalizeDomain(allowedDomain)
	if err != nil {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(pageURL))
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "http":
	default:
		return "", false
	}
	host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", false
	}
	if host == allowed || strings.HasSuffix(host, "."+allowed) {
		return host, true
	}
	return host, false
}

// decodeBase32 tolerates spaces, hyphens, lowercase and missing padding.
func decodeBase32(secret string) ([]byte, error) {
	s := strings.ToUpper(strings.TrimSpace(secret))
	s = strings.NewReplacer(" ", "", "-", "", "\t", "", "\n", "").Replace(s)
	s = strings.TrimRight(s, "=")
	if s == "" {
		return nil, errors.New("empty TOTP secret")
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil {
		return nil, errors.New("invalid base32 TOTP secret")
	}
	return key, nil
}

// ValidateTOTPSecret checks that a TOTP secret is valid base32.
func ValidateTOTPSecret(secret string) error {
	_, err := decodeBase32(secret)
	return err
}

// GenerateTOTP computes an RFC 6238 TOTP code (HMAC-SHA1, 30s step,
// 6 digits) for the given base32 secret and time.
func GenerateTOTP(base32Secret string, now time.Time) (string, error) {
	key, err := decodeBase32(base32Secret)
	if err != nil {
		return "", err
	}
	counter := uint64(now.Unix() / 30)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1000000
	return fmt.Sprintf("%06d", code), nil
}
