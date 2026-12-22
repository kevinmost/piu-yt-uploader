package secrets

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrUnsupportedPlatform is returned when native DPAPI encryption is invoked on a non-Windows OS.
var ErrUnsupportedPlatform = errors.New("Windows DPAPI is only available on Windows")

// Bundle holds all sensitive runtime credentials kept outside plaintext config files.
type Bundle struct {
	GoogleClientID        string `json:"google_client_id,omitempty"`
	GoogleClientSecret    string `json:"google_client_secret,omitempty"`
	OBSWsPassword         string `json:"obs_ws_password,omitempty"`
	CloudflareTunnelToken string `json:"cloudflare_tunnel_token,omitempty"`
	CabToken              string `json:"cab_token,omitempty"`
	EncryptionKeyHex      string `json:"encryption_key_hex,omitempty"`
}

// Codec seals and opens raw secret bytes (implemented by Windows DPAPI on Windows).
type Codec interface {
	Seal(plain []byte) ([]byte, error)
	Open(sealed []byte) ([]byte, error)
}

// Vault persists a Bundle encrypted on disk using a Codec (Windows DPAPI by default).
type Vault struct {
	Path  string
	Codec Codec
}

// DefaultVault returns a Vault at path backed by native OS protection (Windows DPAPI on Windows).
func DefaultVault(path string) *Vault {
	return &Vault{
		Path:  path,
		Codec: nativeCodec{},
	}
}

// Save encrypts and atomically writes b to v.Path.
func (v *Vault) Save(b Bundle) error {
	plain, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("marshal secrets: %w", err)
	}
	sealed, err := v.Codec.Seal(plain)
	if err != nil {
		return fmt.Errorf("seal secrets: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(v.Path), 0o700); err != nil {
		return fmt.Errorf("create secrets dir: %w", err)
	}
	tmp := v.Path + ".tmp"
	if err := os.WriteFile(tmp, sealed, 0o600); err != nil {
		return fmt.Errorf("write temp secrets file: %w", err)
	}
	if err := os.Rename(tmp, v.Path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit secrets file: %w", err)
	}
	return nil
}

// Load reads and decrypts the Bundle at v.Path. Returns (Bundle{}, false, nil) if the file does not exist.
func (v *Vault) Load() (Bundle, bool, error) {
	sealed, err := os.ReadFile(v.Path)
	if errors.Is(err, os.ErrNotExist) {
		return Bundle{}, false, nil
	}
	if err != nil {
		return Bundle{}, false, fmt.Errorf("read secrets file %q: %w", v.Path, err)
	}
	plain, err := v.Codec.Open(sealed)
	if err != nil {
		return Bundle{}, false, fmt.Errorf("decrypt secrets file %q (must be run under the same Windows user account that ran setup): %w", v.Path, err)
	}
	var b Bundle
	if err := json.Unmarshal(plain, &b); err != nil {
		return Bundle{}, false, fmt.Errorf("parse decrypted secrets: %w", err)
	}
	return b, true, nil
}
