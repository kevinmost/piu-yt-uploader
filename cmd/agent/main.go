package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/kevinmost/piu-yt-uploader/internal/agent"
	"github.com/kevinmost/piu-yt-uploader/internal/logging"
	"github.com/kevinmost/piu-yt-uploader/internal/media"
	"github.com/kevinmost/piu-yt-uploader/internal/obs"
	"github.com/kevinmost/piu-yt-uploader/internal/secrets"
	"github.com/kevinmost/piu-yt-uploader/internal/updater"
	"github.com/kevinmost/piu-yt-uploader/internal/youtube"
)

var version = "dev"

type agentConfig struct {
	ServerURL         string `json:"server_url"`
	DataDir           string `json:"data_dir"`
	OBSWsURL          string `json:"obs_ws_url"`
	ReplayDir         string `json:"replay_dir,omitempty"`
	ReplayMaxAgeHours int    `json:"replay_max_age_hours"`
	ReplayMaxFiles    int    `json:"replay_max_files"`
	MaxDurationSec    int    `json:"max_duration_sec"`
	FFmpegPath        string `json:"ffmpeg_path"`
	FFprobePath       string `json:"ffprobe_path"`
	UploadWorkers     int    `json:"upload_workers"`
	GitHubRepo        string `json:"github_repo,omitempty"`

	// Only populated from DPAPI vault or env vars (never written to agent.json on Windows).
	CabToken      string `json:"cab_token,omitempty"`
	OBSWsPassword string `json:"obs_ws_password,omitempty"`
}

func defaultAgentConfig() agentConfig {
	return agentConfig{
		DataDir:           "./data-agent",
		OBSWsURL:          "ws://127.0.0.1:4455",
		ReplayMaxAgeHours: 48,
		ReplayMaxFiles:    20,
		MaxDurationSec:    895,
		FFmpegPath:        "ffmpeg",
		FFprobePath:       "ffprobe",
		UploadWorkers:     2,
		GitHubRepo:        "kevinmost/piu-yt-uploader",
	}
}

func loadAgentConfig(path string) (agentConfig, error) {
	cfg := defaultAgentConfig()
	if path == "" {
		if _, err := os.Stat("agent.json"); err == nil {
			path = "agent.json"
		}
	}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read %q: %w", path, err)
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, fmt.Errorf("parse %q: %w", path, err)
		}
	}
	if v := os.Getenv("DATA_DIR"); v != "" {
		cfg.DataDir = v
	}

	vault := secrets.DefaultVault(filepath.Join(cfg.DataDir, "agent-secrets.dpapi"))
	if bundle, found, err := vault.Load(); err != nil {
		return cfg, err
	} else if found {
		if bundle.CabToken != "" {
			cfg.CabToken = bundle.CabToken
		}
		if bundle.OBSWsPassword != "" {
			cfg.OBSWsPassword = bundle.OBSWsPassword
		}
	}

	if v := os.Getenv("SERVER_URL"); v != "" {
		cfg.ServerURL = v
	}
	if v := os.Getenv("CAB_TOKEN"); v != "" {
		cfg.CabToken = v
	}
	if v := os.Getenv("OBS_WS_URL"); v != "" {
		cfg.OBSWsURL = v
	}
	if v := os.Getenv("OBS_WS_PASSWORD"); v != "" {
		cfg.OBSWsPassword = v
	}
	if v := os.Getenv("REPLAY_DIR"); v != "" {
		cfg.ReplayDir = v
	}
	if v := os.Getenv("FFMPEG_PATH"); v != "" {
		cfg.FFmpegPath = v
	}
	if v := os.Getenv("FFPROBE_PATH"); v != "" {
		cfg.FFprobePath = v
	}

	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if cfg.ServerURL == "" {
		return cfg, errors.New("server_url is required (run `piu-yt-agent setup` or set SERVER_URL)")
	}
	if cfg.CabToken == "" {
		return cfg, errors.New("cab_token is required (run `piu-yt-agent setup` or set CAB_TOKEN)")
	}
	if cfg.ReplayMaxAgeHours <= 0 {
		cfg.ReplayMaxAgeHours = 48
	}
	if cfg.ReplayMaxFiles <= 0 {
		cfg.ReplayMaxFiles = 20
	}
	if cfg.UploadWorkers < 1 {
		cfg.UploadWorkers = 2
	}
	return cfg, nil
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "setup":
			if err := runAgentSetup(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "setup failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "self-update":
			if err := runAgentSelfUpdate(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "self-update failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "version", "--version", "-v":
			fmt.Println(version)
			return
		}
	}

	updater.CleanupOldBinary()

	configPath := flag.String("config", "", "Path to agent.json config file")
	logFileFlag := flag.String("log-file", "", "Path to rolling log file (defaults to <data_dir>/agent.log; '-' disables file logging)")
	defaultTaskName := "PIU-YT-Agent"
	if v, ok := os.LookupEnv("AGENT_TASK_NAME"); ok {
		defaultTaskName = strings.TrimSpace(v)
	}
	taskNameFlag := flag.String("task-name", defaultTaskName, "Windows Scheduled Task name to restart after server-directed update ('' disables auto-restart)")
	disableAutoSync := flag.Bool("disable-auto-sync", false, "Disable server-directed lockstep binary updates")
	flag.Parse()

	logLevel := logging.ParseLevel(os.Getenv("LOG_LEVEL"))
	cfg, cfgErr := loadAgentConfig(*configPath)

	logPath := strings.TrimSpace(*logFileFlag)
	if logPath == "" {
		if envLog := strings.TrimSpace(os.Getenv("LOG_FILE")); envLog != "" {
			logPath = envLog
		} else {
			logPath = filepath.Join(cfg.DataDir, "agent.log")
		}
	}
	if logPath == "-" {
		logPath = ""
	}

	logger, closer, logErr := logging.NewAgentLogger(logPath, logLevel)
	if logErr != nil {
		logger = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
		logger.Warn("Failed to open rolling log file; falling back to stdout only", "log_file", logPath, "err", logErr)
		logPath = ""
	} else {
		defer closer.Close()
	}

	if cfgErr != nil {
		logger.Error("Agent configuration error", "err", cfgErr)
		if closer != nil {
			_ = closer.Close()
		}
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	obsClient := obs.NewClient(cfg.OBSWsURL, cfg.OBSWsPassword, logger)
	lib := media.NewLibrary(
		cfg.ReplayDir,
		time.Duration(cfg.ReplayMaxAgeHours)*time.Hour,
		cfg.ReplayMaxFiles,
		filepath.Join(cfg.DataDir, "thumbs"),
		filepath.Join(cfg.DataDir, "preview"),
		cfg.FFmpegPath,
		cfg.FFprobePath,
		logger,
	)

	// Restore last detected OBS directory if stored locally.
	cachedDirPath := filepath.Join(cfg.DataDir, "obs-record-dir.txt")
	if raw, err := os.ReadFile(cachedDirPath); err == nil {
		lib.SetDetectedDir(strings.TrimSpace(string(raw)))
	}

	trimmer := &media.Trimmer{
		FFmpegPath:     cfg.FFmpegPath,
		FFprobePath:    cfg.FFprobePath,
		MaxDurationSec: cfg.MaxDurationSec,
		TempDir:        filepath.Join(cfg.DataDir, "tmp"),
		Logger:         logger,
	}
	ytUploader := youtube.NewUploader()

	agentCfg := agent.Config{
		ServerURL:     cfg.ServerURL,
		CabToken:      cfg.CabToken,
		AgentVersion:  version,
		ReleaseRepo:   cfg.GitHubRepo,
		UploadWorkers: cfg.UploadWorkers,
		Logger:        logger,
	}
	if !*disableAutoSync {
		taskName := strings.TrimSpace(*taskNameFlag)
		agentCfg.ApplyUpdate = func(updateCtx context.Context, repo, targetTag string) error {
			u := &updater.Updater{
				Repo:           repo,
				CurrentVersion: version,
				AssetPrefix:    "piu-yt-agent",
				GitHubToken:    os.Getenv("GITHUB_TOKEN"),
			}
			res, err := u.UpdateToTag(updateCtx, targetTag)
			if err != nil {
				return err
			}
			if !res.Updated {
				return nil
			}
			return nil
		}
		agentCfg.OnUpdated = func(targetTag string) {
			scheduleSelfRestart(taskName, logger)
			stop()
		}
	}

	ag := agent.New(agentCfg, obsClient, lib, trimmer, ytUploader)

	obsClient.OnRecordDirectory(func(dir string) {
		lib.SetDetectedDir(dir)
		if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
			logger.Warn("Failed to create agent data directory", "dir", cfg.DataDir, "err", err)
		} else if err := os.WriteFile(cachedDirPath, []byte(dir+"\n"), 0o644); err != nil {
			logger.Warn("Failed to cache OBS record directory", "path", cachedDirPath, "err", err)
		}
		ag.NotifyLocalReplayChanged()
	})
	obsClient.OnReplaySaved(func(path string) {
		ag.NotifyLocalReplayChanged()
	})

	go obsClient.Run(ctx)

	logger.Info("PIU Cab Agent started",
		"version", version,
		"server_url", cfg.ServerURL,
		"obs_ws_url", cfg.OBSWsURL,
		"replay_dir", lib.Dir(),
		"log_file", logPath,
		"log_level", logLevel.String(),
		"auto_sync", !*disableAutoSync,
		"task_name", *taskNameFlag,
	)

	ag.Run(ctx)
}

func runAgentSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	configPath := fs.String("config", "agent.json", "Path to non-secret agent.json")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := defaultAgentConfig()
	if raw, err := os.ReadFile(*configPath); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}

	vaultPath := filepath.Join(cfg.DataDir, "agent-secrets.dpapi")
	vault := secrets.DefaultVault(vaultPath)
	var existing secrets.Bundle
	if secrets.NativeSupported() {
		if b, found, err := vault.Load(); err == nil && found {
			existing = b
		}
	}

	r := bufio.NewReader(os.Stdin)
	fmt.Println("=== PIU Cab Agent Setup ===")
	if secrets.NativeSupported() {
		fmt.Printf("Secrets (cab_token, obs_ws_password) will be sealed with Windows DPAPI into %s\n", vaultPath)
		fmt.Println("Zero Google OAuth secrets or player refresh tokens are ever stored on this PC.")
	}
	fmt.Println()

	cfg.ServerURL = promptText(r, "Cloud Run Server URL (e.g. https://piu-yt-xxxx.run.app)", cfg.ServerURL)
	cfg.OBSWsURL = promptText(r, "OBS WebSocket URL", cfg.OBSWsURL)

	bundle := existing
	bundle.CabToken = promptSecret(r, "Cab Agent Token (from Admin UI)", existing.CabToken, true)
	bundle.OBSWsPassword = promptSecret(r, "OBS WebSocket Password (blank if disabled)", existing.OBSWsPassword, false)

	if secrets.NativeSupported() {
		if err := vault.Save(bundle); err != nil {
			return err
		}
		pub := cfg
		pub.CabToken = ""
		pub.OBSWsPassword = ""
		raw, _ := json.MarshalIndent(pub, "", "  ")
		if err := os.WriteFile(*configPath, append(raw, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Printf("\nSaved encrypted secrets to %s (Windows DPAPI).\n", vaultPath)
		fmt.Printf("Saved non-secret settings to %s.\n", *configPath)
	} else {
		cfg.CabToken = bundle.CabToken
		cfg.OBSWsPassword = bundle.OBSWsPassword
		raw, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.WriteFile(*configPath, append(raw, '\n'), 0o600); err != nil {
			return err
		}
		fmt.Printf("\nSaved agent config to %s (mode 0600).\n", *configPath)
	}
	fmt.Println("Agent setup complete!")
	return nil
}

func runAgentSelfUpdate(args []string) error {
	fs := flag.NewFlagSet("self-update", flag.ContinueOnError)
	repo := fs.String("repo", "kevinmost/piu-yt-uploader", "GitHub owner/repo")
	tag := fs.String("tag", "", "Exact GitHub release tag to install (e.g. v0.3.0; defaults to latest)")
	restartTask := fs.String("restart-task", "", "Windows Scheduled Task name to restart after updating")
	if err := fs.Parse(args); err != nil {
		return err
	}

	u := &updater.Updater{
		Repo:           *repo,
		CurrentVersion: version,
		AssetPrefix:    "piu-yt-agent",
		GitHubToken:    os.Getenv("GITHUB_TOKEN"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	var (
		res updater.Result
		err error
	)
	if t := strings.TrimSpace(*tag); t != "" {
		res, err = u.UpdateToTag(ctx, t)
	} else {
		res, err = u.CheckAndUpdate(ctx)
	}
	if err != nil {
		return err
	}
	if !res.Updated {
		fmt.Printf("Already at version %s.\n", res.CurrentVersion)
		return nil
	}
	fmt.Printf("Updated piu-yt-agent: %s -> %s\n", res.CurrentVersion, res.LatestVersion)

	if *restartTask != "" && runtime.GOOS == "windows" {
		_ = exec.Command("schtasks", "/End", "/TN", *restartTask).Run()
		time.Sleep(1500 * time.Millisecond)
		if out, err := exec.Command("schtasks", "/Run", "/TN", *restartTask).CombinedOutput(); err != nil {
			return fmt.Errorf("restart task %q: %w (%s)", *restartTask, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func promptText(r *bufio.Reader, label, def string) string {
	for {
		if def != "" {
			fmt.Printf("%s [%s]: ", label, def)
		} else {
			fmt.Printf("%s: ", label)
		}
		line, _ := r.ReadString('\n')
		val := strings.TrimSpace(line)
		if val == "" {
			val = def
		}
		if val != "" {
			return val
		}
	}
}

func promptSecret(r *bufio.Reader, label, existing string, required bool) string {
	for {
		if existing != "" {
			fmt.Printf("%s [Enter to keep existing]: ", label)
		} else {
			fmt.Printf("%s: ", label)
		}
		var val string
		fd := int(os.Stdin.Fd())
		if term.IsTerminal(fd) {
			raw, err := term.ReadPassword(fd)
			fmt.Println()
			if err != nil && !errors.Is(err, os.ErrClosed) {
				line, _ := r.ReadString('\n')
				val = strings.TrimSpace(line)
			} else {
				val = strings.TrimSpace(string(raw))
			}
		} else {
			line, _ := r.ReadString('\n')
			val = strings.TrimSpace(line)
		}
		if val == "" {
			if existing != "" {
				return existing
			}
			if !required {
				return ""
			}
			fmt.Println("  This field is required.")
			continue
		}
		return val
	}
}
