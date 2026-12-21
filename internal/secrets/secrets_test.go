package secrets

import "testing"

func TestEncryptRoundTrip(t *testing.T) {
	box, err := NewBox([]byte("test-master-key-material-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := box.EncryptString("hello secret")
	if err != nil {
		t.Fatal(err)
	}
	if enc == "hello secret" {
		t.Fatal("not encrypted")
	}
	dec, err := box.DecryptString(enc)
	if err != nil || dec != "hello secret" {
		t.Fatalf("dec=%q err=%v", dec, err)
	}
	other, _ := NewBox([]byte("different-key-material-01234567890"))
	if _, err := other.DecryptString(enc); err == nil {
		t.Fatal("wrong key should fail")
	}
}

func TestPassword(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("correct horse", h) {
		t.Fatal("verify failed")
	}
	if VerifyPassword("wrong", h) {
		t.Fatal("wrong password accepted")
	}
}
