package obs

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const DefaultWebSocketPort = 4455

// WebSocketFileConfig represents the persisted obs-websocket plugin config.json.
type WebSocketFileConfig struct {
	Path           string
	Exists         bool
	ServerEnabled  bool
	ServerPort     int
	AuthRequired   bool
	ServerPassword string
	AlertsEnabled  bool
	FirstLoad      bool
}

// DefaultWebSocketConfigPath resolves the standard OS-specific path to obs-websocket/config.json.
func DefaultWebSocketConfigPath() string {
	switch runtime.GOOS {
	case "windows":
		base := strings.TrimSpace(os.Getenv("APPDATA"))
		if base == "" {
			if dir, err := os.UserConfigDir(); err == nil {
				base = dir
			}
		}
		if base == "" {
			return ""
		}
		return filepath.Join(base, "obs-studio", "plugin_config", "obs-websocket", "config.json")
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		return filepath.Join(home, "Library", "Application Support", "obs-studio", "plugin_config", "obs-websocket", "config.json")
	default:
		var candidates []string
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
			candidates = append(candidates, filepath.Join(xdg, "obs-studio", "plugin_config", "obs-websocket", "config.json"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates, filepath.Join(home, ".config", "obs-studio", "plugin_config", "obs-websocket", "config.json"))
			candidates = append(candidates, filepath.Join(home, ".var", "app", "com.obsproject.Studio", "config", "obs-studio", "plugin_config", "obs-websocket", "config.json"))
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				return c
			}
		}
		// Check if Flatpak obs-studio directory exists when config.json itself doesn't exist yet.
		if len(candidates) >= 2 {
			for _, c := range candidates {
				obsDir := filepath.Dir(filepath.Dir(filepath.Dir(c)))
				if _, err := os.Stat(obsDir); err == nil {
					return c
				}
			}
			return candidates[0]
		}
		if len(candidates) == 1 {
			return candidates[0]
		}
		return ""
	}
}

// ReadWebSocketConfig reads and parses obs-websocket's config.json.
// If the file does not exist, it returns Exists=false and ServerPort=4455 with nil error.
func ReadWebSocketConfig(path string) (WebSocketFileConfig, error) {
	cfg := WebSocketFileConfig{
		Path:       path,
		ServerPort: DefaultWebSocketPort,
	}
	if strings.TrimSpace(path) == "" {
		return cfg, errors.New("obs-websocket config path is empty")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("read obs-websocket config %q: %w", path, err)
	}
	cfg.Exists = true

	var doc struct {
		FirstLoad      bool   `json:"first_load"`
		ServerEnabled  bool   `json:"server_enabled"`
		ServerPort     int    `json:"server_port"`
		AlertsEnabled  bool   `json:"alerts_enabled"`
		AuthRequired   bool   `json:"auth_required"`
		ServerPassword string `json:"server_password"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return cfg, fmt.Errorf("parse obs-websocket config %q: %w", path, err)
	}
	cfg.FirstLoad = doc.FirstLoad
	cfg.ServerEnabled = doc.ServerEnabled
	if doc.ServerPort > 0 && doc.ServerPort <= 65535 {
		cfg.ServerPort = doc.ServerPort
	}
	cfg.AlertsEnabled = doc.AlertsEnabled
	cfg.AuthRequired = doc.AuthRequired
	cfg.ServerPassword = doc.ServerPassword
	return cfg, nil
}

// WriteWebSocketConfig atomically enables obs-websocket in config.json while preserving unknown keys.
// It always sets "first_load": false so OBS will not overwrite server_password on next startup.
func WriteWebSocketConfig(path string, port int, password string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("obs-websocket config path is empty")
	}
	if port <= 0 || port > 65535 {
		port = DefaultWebSocketPort
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create obs-websocket config dir %q: %w", dir, err)
	}

	doc := make(map[string]any)
	if raw, err := os.ReadFile(path); err == nil {
		var existing map[string]any
		if json.Unmarshal(raw, &existing) == nil && existing != nil {
			doc = existing
		}
	}

	doc["first_load"] = false
	doc["server_enabled"] = true
	doc["server_port"] = port
	doc["auth_required"] = password != ""
	doc["server_password"] = password
	if _, ok := doc["alerts_enabled"]; !ok {
		doc["alerts_enabled"] = false
	}

	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal obs-websocket config: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(dir, ".config-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp obs-websocket config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod temp obs-websocket config: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp obs-websocket config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp obs-websocket config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("replace obs-websocket config %q: %w", path, err)
	}
	return nil
}

// GenerateWebSocketPassword returns a random 24-character URL/shell-safe password.
func GenerateWebSocketPassword() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random OBS WebSocket password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// IsOBSRunning performs a best-effort check for whether OBS Studio is currently running.
func IsOBSRunning() bool {
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", "IMAGENAME eq obs64.exe", "/NH").Output()
		if err != nil {
			return false
		}
		return strings.Contains(strings.ToLower(string(out)), "obs64.exe")
	}
	err := exec.Command("pgrep", "-x", "obs").Run()
	return err == nil
}
