package config

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/secrets"
)

// Config holds all runtime configuration for piu-yt-uploader.
// On Windows, sensitive fields are stored encrypted in data/secrets.dpapi (via `setup`)
// rather than plaintext in config.json.
type Config struct {
	ListenAddr            string `json:"listen_addr"`
	PublicBaseURL         string `json:"public_base_url"`
	DataDir               string `json:"data_dir"`
	EncryptionKeyHex      string `json:"encryption_key_hex,omitempty"`
	GoogleClientID        string `json:"google_client_id,omitempty"`
	GoogleClientSecret    string `json:"google_client_secret,omitempty"`
	OBSWsURL              string `json:"obs_ws_url"`
	OBSWsPassword         string `json:"obs_ws_password,omitempty"`
	OBSSaveTimeoutSec     int    `json:"obs_save_timeout_sec"`
	ReplayDir             string `json:"replay_dir,omitempty"`
	ReplayMaxAgeHours     int    `json:"replay_max_age_hours"`
	ReplayMaxFiles        int    `json:"replay_max_files"`
	CloudflareTunnelToken string `json:"cloudflare_tunnel_token,omitempty"`
	CloudflaredPath       string `json:"cloudflared_path,omitempty"`
	MaxDurationSec        int    `json:"max_duration_sec"`
	FFmpegPath            string `json:"ffmpeg_path"`
	FFprobePath           string `json:"ffprobe_path"`
	UploadWorkers         int    `json:"upload_workers"`
	TitlePrefix           string `json:"title_prefix"`
	Timezone              string `json:"timezone,omitempty"`
	SessionTTLDays        int    `json:"session_ttl_days"`
	GitHubRepo            string `json:"github_repo,omitempty"`
	CookieSecure          *bool  `json:"cookie_secure,omitempty"`

	Location *time.Location `json:"-"`
}

// Default returns a Config populated with safe defaults.
func Default() Config {
	return Config{
		ListenAddr:        "127.0.0.1:8080",
		PublicBaseURL:     "http://localhost:8080",
		DataDir:           "./data",
		OBSWsURL:          "ws://127.0.0.1:4455",
		OBSSaveTimeoutSec: 30,
		ReplayMaxAgeHours: 48,
		ReplayMaxFiles:    20,
		MaxDurationSec:    895, // 14m55s — safely under YouTube's 15:00 cap for unverified channels
		FFmpegPath:        "ffmpeg",
		FFprobePath:       "ffprobe",
		UploadWorkers:     2,
		TitlePrefix:       "PIU Replay",
		SessionTTLDays:    90,
		GitHubRepo:        "kevinmost/piu-yt-uploader",
	}
}

// Load loads configuration from an optional .env file, an optional JSON config file,
// an optional DPAPI-encrypted secrets vault (data/secrets.dpapi), and environment variables
// (env vars take highest precedence).
func Load(configPath string) (Config, error) {
	_ = loadDotEnv(".env")

	cfg := Default()

	if configPath == "" {
		if envPath := strings.TrimSpace(os.Getenv("CONFIG_PATH")); envPath != "" {
			configPath = envPath
		} else if _, err := os.Stat("config.json"); err == nil {
			configPath = "config.json"
		}
	}

	if configPath != "" {
		raw, err := os.ReadFile(configPath)
		if err != nil {
			return cfg, fmt.Errorf("read config file %q: %w", configPath, err)
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config file %q: %w", configPath, err)
		}
	}

	// Allow DATA_DIR env var to locate secrets.dpapi before decrypting the vault.
	if v := os.Getenv("DATA_DIR"); v != "" {
		cfg.DataDir = v
	}

	// Overlay DPAPI-encrypted secrets vault if present.
	if bundle, found, err := secrets.DefaultVault(cfg.SecretsVaultPath()).Load(); err != nil {
		return cfg, err
	} else if found {
		applySecrets(&cfg, bundle)
	}

	applyEnv(&cfg)

	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	if cfg.PublicBaseURL == "" {
		return cfg, errors.New("public_base_url must not be empty")
	}
	if cfg.GoogleClientID == "" {
		return cfg, errors.New("google_client_id is required (run `piu-yt-uploader setup` or set GOOGLE_CLIENT_ID)")
	}
	if cfg.GoogleClientSecret == "" {
		return cfg, errors.New("google_client_secret is required (run `piu-yt-uploader setup` or set GOOGLE_CLIENT_SECRET)")
	}
	if cfg.UploadWorkers < 1 {
		cfg.UploadWorkers = 1
	}
	if cfg.OBSSaveTimeoutSec < 5 {
		cfg.OBSSaveTimeoutSec = 5
	}
	if cfg.SessionTTLDays < 1 {
		cfg.SessionTTLDays = 30
	}
	if cfg.TitlePrefix == "" {
		cfg.TitlePrefix = "PIU Replay"
	}
	if cfg.GitHubRepo == "" {
		cfg.GitHubRepo = "kevinmost/piu-yt-uploader"
	}
	if cfg.ReplayMaxAgeHours <= 0 {
		cfg.ReplayMaxAgeHours = 48
	}
	if cfg.ReplayMaxFiles <= 0 {
		cfg.ReplayMaxFiles = 20
	}

	if cfg.Timezone != "" {
		loc, err := time.LoadLocation(cfg.Timezone)
		if err != nil {
			return cfg, fmt.Errorf("invalid timezone %q: %w", cfg.Timezone, err)
		}
		cfg.Location = loc
	} else {
		cfg.Location = time.Local
	}

	return cfg, nil
}

// SavePublicConfig writes only non-secret settings to path, stripping all credentials.
func SavePublicConfig(path string, cfg Config) error {
	pub := cfg
	pub.EncryptionKeyHex = ""
	pub.GoogleClientID = ""
	pub.GoogleClientSecret = ""
	pub.OBSWsPassword = ""
	pub.CloudflareTunnelToken = ""

	raw, err := json.MarshalIndent(pub, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, raw, 0o644)
}

func applySecrets(cfg *Config, b secrets.Bundle) {
	if b.GoogleClientID != "" {
		cfg.GoogleClientID = b.GoogleClientID
	}
	if b.GoogleClientSecret != "" {
		cfg.GoogleClientSecret = b.GoogleClientSecret
	}
	if b.OBSWsPassword != "" {
		cfg.OBSWsPassword = b.OBSWsPassword
	}
	if b.CloudflareTunnelToken != "" {
		cfg.CloudflareTunnelToken = b.CloudflareTunnelToken
	}
	if b.EncryptionKeyHex != "" {
		cfg.EncryptionKeyHex = b.EncryptionKeyHex
	}
}

// UseSecureCookies returns whether session cookies should carry the Secure flag.
func (c Config) UseSecureCookies() bool {
	if c.CookieSecure != nil {
		return *c.CookieSecure
	}
	return strings.HasPrefix(strings.ToLower(c.PublicBaseURL), "https://")
}

// RedirectURL returns the Google OAuth callback URL.
func (c Config) RedirectURL() string {
	return c.PublicBaseURL + "/auth/google/callback"
}

// TempDir returns the directory used for temporary trimmed video files.
func (c Config) TempDir() string {
	return filepath.Join(c.DataDir, "tmp")
}

// ThumbsDir returns the directory used for cached replay JPEG thumbnails.
func (c Config) ThumbsDir() string {
	return filepath.Join(c.DataDir, "thumbs")
}

// PreviewDir returns the directory used for cached browser-playable MP4 previews (remuxed from MKV).
func (c Config) PreviewDir() string {
	return filepath.Join(c.DataDir, "preview")
}

// BinDir returns the directory used for managed helper binaries (such as cloudflared).
func (c Config) BinDir() string {
	return filepath.Join(c.DataDir, "bin")
}

// DBPath returns the SQLite database file path.
func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "piu-yt-uploader.db")
}

// KeyPath returns the fallback encryption key file path (used when not stored in DPAPI vault).
func (c Config) KeyPath() string {
	return filepath.Join(c.DataDir, "secret.key")
}

// SecretsVaultPath returns the DPAPI-encrypted secrets bundle path.
func (c Config) SecretsVaultPath() string {
	return filepath.Join(c.DataDir, "secrets.dpapi")
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("LISTEN_ADDR"); v != "" {
		cfg.ListenAddr = v
	}
	if v := os.Getenv("PUBLIC_BASE_URL"); v != "" {
		cfg.PublicBaseURL = v
	}
	if v := os.Getenv("DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	if v := os.Getenv("ENCRYPTION_KEY_HEX"); v != "" {
		cfg.EncryptionKeyHex = v
	}
	if v := os.Getenv("GOOGLE_CLIENT_ID"); v != "" {
		cfg.GoogleClientID = v
	}
	if v := os.Getenv("GOOGLE_CLIENT_SECRET"); v != "" {
		cfg.GoogleClientSecret = v
	}
	if v := os.Getenv("OBS_WS_URL"); v != "" {
		cfg.OBSWsURL = v
	}
	if v := os.Getenv("OBS_WS_PASSWORD"); v != "" {
		cfg.OBSWsPassword = v
	}
	if v := os.Getenv("OBS_SAVE_TIMEOUT_SEC"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.OBSSaveTimeoutSec = n
		}
	}
	if v := os.Getenv("REPLAY_DIR"); v != "" {
		cfg.ReplayDir = v
	}
	if v := os.Getenv("REPLAY_MAX_AGE_HOURS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.ReplayMaxAgeHours = n
		}
	}
	if v := os.Getenv("REPLAY_MAX_FILES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.ReplayMaxFiles = n
		}
	}
	if v := os.Getenv("CLOUDFLARE_TUNNEL_TOKEN"); v != "" {
		cfg.CloudflareTunnelToken = v
	}
	if v := os.Getenv("CLOUDFLARED_PATH"); v != "" {
		cfg.CloudflaredPath = v
	}
	if v := os.Getenv("MAX_DURATION_SEC"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.MaxDurationSec = n
		}
	}
	if v := os.Getenv("FFMPEG_PATH"); v != "" {
		cfg.FFmpegPath = v
	}
	if v := os.Getenv("FFPROBE_PATH"); v != "" {
		cfg.FFprobePath = v
	}
	if v := os.Getenv("UPLOAD_WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.UploadWorkers = n
		}
	}
	if v := os.Getenv("TITLE_PREFIX"); v != "" {
		cfg.TitlePrefix = v
	}
	if v := os.Getenv("TIMEZONE"); v != "" {
		cfg.Timezone = v
	}
	if v := os.Getenv("SESSION_TTL_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.SessionTTLDays = n
		}
	}
	if v := os.Getenv("GITHUB_REPO"); v != "" {
		cfg.GitHubRepo = v
	}
	if v := os.Getenv("COOKIE_SECURE"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.CookieSecure = &b
		}
	}
}

// loadDotEnv loads KEY=VALUE lines from path into process environment if not already set.
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k != "" && os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
	return scanner.Err()
}
