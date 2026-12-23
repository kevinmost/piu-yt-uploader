package obs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestReadWebSocketConfigMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "obs-websocket", "config.json")
	cfg, err := ReadWebSocketConfig(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Exists {
		t.Fatalf("expected Exists=false, got true")
	}
	if cfg.ServerPort != DefaultWebSocketPort {
		t.Fatalf("expected default port %d, got %d", DefaultWebSocketPort, cfg.ServerPort)
	}
	if cfg.Path != path {
		t.Fatalf("expected path %q, got %q", path, cfg.Path)
	}
}

func TestReadWriteWebSocketConfigPreservesUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	initial := `{
  "first_load": true,
  "server_enabled": false,
  "server_port": 4456,
  "auth_required": false,
  "server_password": "",
  "alerts_enabled": true,
  "custom_extra_key": "keep-me"
}
`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatalf("write initial: %v", err)
	}

	got, err := ReadWebSocketConfig(path)
	if err != nil {
		t.Fatalf("ReadWebSocketConfig: %v", err)
	}
	if !got.Exists || !got.FirstLoad || got.ServerEnabled || got.ServerPort != 4456 || !got.AlertsEnabled {
		t.Fatalf("unexpected parsed config: %+v", got)
	}

	if err := WriteWebSocketConfig(path, 4456, "s3cr3t-pass"); err != nil {
		t.Fatalf("WriteWebSocketConfig: %v", err)
	}

	updated, err := ReadWebSocketConfig(path)
	if err != nil {
		t.Fatalf("ReadWebSocketConfig after write: %v", err)
	}
	if updated.FirstLoad {
		t.Fatalf("expected first_load=false after write")
	}
	if !updated.ServerEnabled || !updated.AuthRequired || updated.ServerPassword != "s3cr3t-pass" || updated.ServerPort != 4456 {
		t.Fatalf("unexpected updated config: %+v", updated)
	}
	if !updated.AlertsEnabled {
		t.Fatalf("expected existing alerts_enabled=true to be preserved")
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read raw: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	if m["custom_extra_key"] != "keep-me" {
		t.Fatalf("expected custom_extra_key to be preserved, got %v", m["custom_extra_key"])
	}
}

func TestWriteWebSocketConfigNewFileAndNoAuth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plugin_config", "obs-websocket", "config.json")
	if err := WriteWebSocketConfig(path, 0, ""); err != nil {
		t.Fatalf("WriteWebSocketConfig: %v", err)
	}
	cfg, err := ReadWebSocketConfig(path)
	if err != nil {
		t.Fatalf("ReadWebSocketConfig: %v", err)
	}
	if !cfg.Exists || !cfg.ServerEnabled || cfg.FirstLoad {
		t.Fatalf("unexpected cfg flags: %+v", cfg)
	}
	if cfg.ServerPort != DefaultWebSocketPort {
		t.Fatalf("expected default port %d, got %d", DefaultWebSocketPort, cfg.ServerPort)
	}
	if cfg.AuthRequired || cfg.ServerPassword != "" {
		t.Fatalf("expected auth_required=false and empty password, got %+v", cfg)
	}
	if cfg.AlertsEnabled {
		t.Fatalf("expected alerts_enabled=false default for new file")
	}
}

func TestGenerateWebSocketPassword(t *testing.T) {
	p1, err := GenerateWebSocketPassword()
	if err != nil {
		t.Fatalf("GenerateWebSocketPassword: %v", err)
	}
	p2, err := GenerateWebSocketPassword()
	if err != nil {
		t.Fatalf("GenerateWebSocketPassword: %v", err)
	}
	if len(p1) != 24 || len(p2) != 24 {
		t.Fatalf("expected 24-char passwords, got %d and %d", len(p1), len(p2))
	}
	if p1 == p2 {
		t.Fatalf("expected unique passwords, both were %q", p1)
	}
}
