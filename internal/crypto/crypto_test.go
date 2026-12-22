package crypto

import (
	"bytes"
	"path/filepath"
	"testing"
)

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key, err := LoadOrCreateKey("", filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateKey: %v", err)
	}
	box, err := NewBox(key)
	if err != nil {
		t.Fatalf("NewBox: %v", err)
	}

	const secret = "1//0g-example-refresh-token-value"
	enc1, err := box.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	enc2, err := box.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt 2: %v", err)
	}
	if enc1 == enc2 {
		t.Fatal("expected random nonces to produce distinct ciphertexts")
	}

	dec, err := box.Decrypt(enc1)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if dec != secret {
		t.Fatalf("Decrypt = %q, want %q", dec, secret)
	}
}

func TestLoadOrCreateKeyPersists(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "nested", "secret.key")
	k1, err := LoadOrCreateKey("", keyPath)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	k2, err := LoadOrCreateKey("", keyPath)
	if err != nil {
		t.Fatalf("reload key: %v", err)
	}
	if !bytes.Equal(k1, k2) {
		t.Fatal("reloaded key did not match created key")
	}
}
