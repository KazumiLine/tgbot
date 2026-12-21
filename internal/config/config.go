// Package config loads runtime configuration from env and the data dir.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	Addr      string
	DataDir   string
	DBPath    string
	MasterKey []byte
	AdminUser string
	AdminPass string // only from env; empty means generate/store hash
	CursorKey string
	Workspace string // default workspace dir for host tools
}

func Load() (*Config, error) {
	dataDir := envOr("TGAGENT_DATA_DIR", "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	key, err := masterKey(dataDir)
	if err != nil {
		return nil, err
	}
	ws := envOr("TGAGENT_WORKSPACE", filepath.Join(dataDir, "workspace"))
	_ = os.MkdirAll(ws, 0o700)
	return &Config{
		Addr:      envOr("TGAGENT_ADDR", "127.0.0.1:8787"),
		DataDir:   dataDir,
		DBPath:    filepath.Join(dataDir, "tgagent.db"),
		MasterKey: key,
		AdminUser: envOr("TGAGENT_ADMIN_USER", "admin"),
		AdminPass: os.Getenv("TGAGENT_ADMIN_PASSWORD"),
		CursorKey: os.Getenv("CURSOR_API_KEY"),
		Workspace: ws,
	}, nil
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func masterKey(dataDir string) ([]byte, error) {
	if v := os.Getenv("TGAGENT_MASTER_KEY"); v != "" {
		if raw, err := base64.StdEncoding.DecodeString(v); err == nil && len(raw) == 32 {
			return raw, nil
		}
		return []byte(v), nil // passphrase, hashed in secrets.NewBox
	}
	path := filepath.Join(dataDir, "master.key")
	if raw, err := os.ReadFile(path); err == nil {
		if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw))); err == nil && len(dec) == 32 {
			return dec, nil
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return key, nil
}
