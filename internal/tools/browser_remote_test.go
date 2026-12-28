package tools

import "testing"

func TestValidateRemoteURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"https://example.com/login", "https://example.com/login", false},
		{"http://127.0.0.1:8080/test", "http://127.0.0.1:8080/test", false},
		{"example.com", "https://example.com", false},
		{"example.com/path?a=1", "https://example.com/path?a=1", false},
		{"localhost:3000/app", "https://localhost:3000/app", false},
		{"", "", true},
		{"   ", "", true},
		{"file:///etc/passwd", "", true},
		{"FILE:///etc/passwd", "", true},
		{"javascript:alert(1)", "", true},
		{"JavaScript:void(0)", "", true},
		{"data:text/html,<h1>hi</h1>", "", true},
		{"chrome://settings", "", true},
		{"about:blank", "", true},
		{"ftp://example.com", "", true},
		{"https://example.com with space", "", true},
	}
	for _, tc := range cases {
		got, err := ValidateRemoteURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ValidateRemoteURL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ValidateRemoteURL(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ValidateRemoteURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
