package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestViewImageAndCheckImagePath(t *testing.T) {
	st := testStore(t)
	dataDir := t.TempDir()
	ssDir := filepath.Join(dataDir, "screenshots")
	mediaDir := filepath.Join(dataDir, "media", "acct1")
	_ = os.MkdirAll(ssDir, 0o700)
	_ = os.MkdirAll(mediaDir, 0o700)

	ssPath := filepath.Join(ssDir, "screenshot-1.png")
	mediaPath := filepath.Join(mediaDir, "100_1.jpg")
	keyPath := filepath.Join(dataDir, "master.key")
	fakeImgKey := filepath.Join(ssDir, "master.key.png")
	for _, f := range []string{ssPath, mediaPath, keyPath, fakeImgKey} {
		if err := os.WriteFile(f, []byte{0x89, 0x50, 0x4e, 0x47}, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	d := &Deps{Store: st, DataDir: dataDir, Workspace: t.TempDir()}
	spec := specByName(t, "view_image")

	// Allowed: screenshot under DataDir/screenshots
	args, _ := json.Marshal(map[string]string{"path": ssPath})
	res, err := ExecuteMulti(context.Background(), d, operatorTC, spec, args)
	if err != nil {
		t.Fatalf("view_image screenshot failed: %v", err)
	}
	if len(res.Parts) != 2 || res.Parts[1].Type != schema.ToolPartTypeImage || res.Parts[1].Image.MIMEType != "image/png" {
		t.Fatalf("unexpected ToolResult: %+v", res)
	}

	// Allowed: incoming media under DataDir/media
	args2, _ := json.Marshal(map[string]string{"path": mediaPath})
	res2, err := ExecuteMulti(context.Background(), d, operatorTC, spec, args2)
	if err != nil || res2.Parts[1].Image.MIMEType != "image/jpeg" {
		t.Fatalf("view_image media failed: err=%v res=%+v", err, res2)
	}

	// Blocked: master.key in DataDir
	args3, _ := json.Marshal(map[string]string{"path": keyPath})
	if _, err := ExecuteMulti(context.Background(), d, operatorTC, spec, args3); err == nil {
		t.Fatal("expected master.key to be blocked")
	}

	// Blocked: sensitive filename inside screenshots dir
	args4, _ := json.Marshal(map[string]string{"path": fakeImgKey})
	if _, err := ExecuteMulti(context.Background(), d, operatorTC, spec, args4); err == nil {
		t.Fatal("expected sensitive filename master.key.png to be blocked")
	}
}
