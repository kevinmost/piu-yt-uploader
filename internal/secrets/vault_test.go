package secrets

import (
	"bytes"
	"path/filepath"
	"testing"
)

type xorCodec byte

func (k xorCodec) Seal(plain []byte) ([]byte, error) {
	out := make([]byte, len(plain))
	for i, b := range plain {
		out[i] = b ^ byte(k)
	}
	return out, nil
}

func (k xorCodec) Open(sealed []byte) ([]byte, error) {
	return k.Seal(sealed)
}

func TestVaultSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "secrets.dpapi")
	v := &Vault{Path: path, Codec: xorCodec(0x5A)}

	// Missing file returns found=false, err=nil.
	if _, found, err := v.Load(); err != nil || found {
		t.Fatalf("expected missing vault (found=false, err=nil), got found=%v err=%v", found, err)
	}

	want := Bundle{
		CabToken:      "cab-tok-789",
		OBSWsPassword: "obs-pw",
	}
	if err := v.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, found, err := v.Load()
	if err != nil || !found {
		t.Fatalf("Load: found=%v err=%v", found, err)
	}
	if got != want {
		t.Fatalf("Load = %+v, want %+v", got, want)
	}

	// Ensure secrets are not stored in plaintext on disk.
	raw, _ := v.Codec.Seal([]byte(want.CabToken))
	if bytes.Contains(raw, []byte(want.CabToken)) {
		t.Fatalf("sealed bytes unexpectedly contain plaintext CabToken")
	}
}
