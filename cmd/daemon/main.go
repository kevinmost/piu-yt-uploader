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
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/kevinmost/stream-cab/internal/daemon"
	"github.com/kevinmost/stream-cab/internal/logging"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/secrets"
	"github.com/kevinmost/stream-cab/internal/updater"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

var version = "dev"

type daemonConfig struct {
	ServerURL          string `json:"server_url"`
	DataDir            string `json:"data_dir"`
	OBSWsURL           string `json:"obs_ws_url"`
	DVRDir             string `json:"dvr_dir,omitempty"`
	DVRRetentionHours  int    `json:"dvr_retention_hours"`
	DVRChunkMinutes    int    `json:"dvr_chunk_minutes"`
	AutoStartRecording *bool  `json:"auto_start_recording,omitempty"`
	FFmpegPath         string `json:"ffmpeg_path"`
	FFprobePath        string `json:"ffprobe_path"`
	UploadWorkers      int    `json:"upload_workers"`
	GitHubRepo         string `json:"github_repo,omitempty"`

	// Only populated from DPAPI vault or env vars (never written to daemon.json on Windows).
	CabToken      string `json:"cab_token,omitempty"`
	OBSWsPassword string `json:"obs_ws_password,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

func autoStartEnabled(cfg daemonConfig) bool {
	if cfg.AutoStartRecording == nil {
		return true
	}
	return *cfg.AutoStartRecording
}

func defaultDaemonConfig() daemonConfig {
	return daemonConfig{
		DataDir:            "./data-daemon",
		OBSWsURL:           "ws://127.0.0.1:4455",
		DVRRetentionHours:  6,
		DVRChunkMinutes:    5,
		AutoStartRecording: boolPtr(true),
		FFmpegPath:         "ffmpeg",
		FFprobePath:        "ffprobe",
		UploadWorkers:      2,
		GitHubRepo:         "kevinmost/stream-cab",
	}
}

func loadDaemonConfig(path string) (daemonConfig, error) {
	cfg := defaultDaemonConfig()
	if path == "" {
		if _, err := os.Stat("daemon.json"); err == nil {
			path = "daemon.json"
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
	if v := envOr("STREAM_CAB_DATA_DIR", "DATA_DIR"); v != "" {
		cfg.DataDir = v
	}

	vault := secrets.DefaultVault(filepath.Join(cfg.DataDir, "daemon-secrets.dpapi"))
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

	if v := envOr("STREAM_CAB_SERVER_URL", "SERVER_URL"); v != "" {
		cfg.ServerURL = v
	}
	if v := envOr("STREAM_CAB_TOKEN", "CAB_TOKEN"); v != "" {
		cfg.CabToken = v
	}
	if v := envOr("STREAM_CAB_OBS_WS_URL", "OBS_WS_URL"); v != "" {
		cfg.OBSWsURL = v
	}
	if v := envOr("STREAM_CAB_OBS_PASSWORD", "OBS_WS_PASSWORD"); v != "" {
		cfg.OBSWsPassword = v
	}
	if v := envOr("STREAM_CAB_DVR_DIR"); v != "" {
		cfg.DVRDir = v
	}
	if v := envOr("STREAM_CAB_DVR_RETENTION_HOURS"); v != "" {
		hours, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return cfg, fmt.Errorf("invalid STREAM_CAB_DVR_RETENTION_HOURS %q: %w", v, err)
		}
		cfg.DVRRetentionHours = hours
	}
	if v := envOr("STREAM_CAB_DVR_CHUNK_MINUTES"); v != "" {
		mins, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return cfg, fmt.Errorf("invalid STREAM_CAB_DVR_CHUNK_MINUTES %q: %w", v, err)
		}
		cfg.DVRChunkMinutes = mins
	}
	if v := envOr("STREAM_CAB_AUTO_START_RECORDING"); v != "" {
		autoStart, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return cfg, fmt.Errorf("invalid STREAM_CAB_AUTO_START_RECORDING %q: %w", v, err)
		}
		cfg.AutoStartRecording = boolPtr(autoStart)
	}
	if v := envOr("STREAM_CAB_FFMPEG_PATH", "FFMPEG_PATH"); v != "" {
		cfg.FFmpegPath = v
	}
	if v := envOr("STREAM_CAB_FFPROBE_PATH", "FFPROBE_PATH"); v != "" {
		cfg.FFprobePath = v
	}

	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if cfg.ServerURL == "" {
		return cfg, errors.New("server_url is required (run `stream-cab-daemon.exe setup` or set STREAM_CAB_SERVER_URL)")
	}
	if cfg.CabToken == "" {
		return cfg, errors.New("cab_token is required (run `stream-cab-daemon.exe setup` or set STREAM_CAB_TOKEN)")
	}
	if cfg.DVRRetentionHours <= 0 {
		cfg.DVRRetentionHours = 6
	}
	if cfg.DVRChunkMinutes <= 0 {
		cfg.DVRChunkMinutes = 5
	}
	if cfg.AutoStartRecording == nil {
		cfg.AutoStartRecording = boolPtr(true)
	}
	if cfg.UploadWorkers < 1 {
		cfg.UploadWorkers = 2
	}
	return cfg, nil
}

func loadOBSConnectionSettings(path string) (daemonConfig, error) {
	cfg := defaultDaemonConfig()
	if path == "" {
		if _, err := os.Stat("daemon.json"); err == nil {
			path = "daemon.json"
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
	if v := envOr("STREAM_CAB_DATA_DIR", "DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	vault := secrets.DefaultVault(filepath.Join(cfg.DataDir, "daemon-secrets.dpapi"))
	if bundle, found, err := vault.Load(); err == nil && found {
		if bundle.OBSWsPassword != "" {
			cfg.OBSWsPassword = bundle.OBSWsPassword
		}
	}
	if v := envOr("STREAM_CAB_OBS_WS_URL", "OBS_WS_URL"); v != "" {
		cfg.OBSWsURL = v
	}
	if v := envOr("STREAM_CAB_OBS_PASSWORD", "OBS_WS_PASSWORD"); v != "" {
		cfg.OBSWsPassword = v
	}
	if v := envOr("STREAM_CAB_DVR_DIR"); v != "" {
		cfg.DVRDir = v
	}
	if v := envOr("STREAM_CAB_DVR_CHUNK_MINUTES"); v != "" {
		if mins, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && mins > 0 {
			cfg.DVRChunkMinutes = mins
		}
	}
	if v := envOr("STREAM_CAB_AUTO_START_RECORDING"); v != "" {
		if autoStart, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			cfg.AutoStartRecording = boolPtr(autoStart)
		}
	}
	if cfg.DVRChunkMinutes <= 0 {
		cfg.DVRChunkMinutes = 5
	}
	if cfg.AutoStartRecording == nil {
		cfg.AutoStartRecording = boolPtr(true)
	}
	return cfg, nil
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "setup":
			if err := runDaemonSetup(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "setup failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "configure-obs":
			if err := runConfigureOBS(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "configure-obs failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "self-update":
			if err := runDaemonSelfUpdate(os.Args[2:]); err != nil {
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

	defaultConfigPath := os.Getenv("STREAM_CAB_CONFIG")
	configPath := flag.String("config", defaultConfigPath, "Path to daemon.json config file")
	logFileFlag := flag.String("log-file", "", "Path to rolling log file (defaults to <data_dir>/daemon.log; '-' disables file logging)")
	defaultTaskName := "StreamCab-Daemon"
	if v, ok := os.LookupEnv("STREAM_CAB_TASK_NAME"); ok {
		defaultTaskName = strings.TrimSpace(v)
	}
	taskNameFlag := flag.String("task-name", defaultTaskName, "Windows Scheduled Task name to restart after server-directed update ('' disables auto-restart)")
	disableAutoSync := flag.Bool("disable-auto-sync", false, "Disable server-directed lockstep binary updates")
	flag.Parse()

	logLevel := logging.ParseLevel(envOr("STREAM_CAB_LOG_LEVEL", "LOG_LEVEL"))
	cfg, cfgErr := loadDaemonConfig(*configPath)

	logPath := strings.TrimSpace(*logFileFlag)
	if logPath == "" {
		if envLog := strings.TrimSpace(envOr("STREAM_CAB_LOG_FILE", "LOG_FILE")); envLog != "" {
			logPath = envLog
		} else {
			logPath = filepath.Join(cfg.DataDir, "daemon.log")
		}
	}
	if logPath == "-" {
		logPath = ""
	}

	logger, closer, logErr := logging.NewDaemonLogger(logPath, logLevel)
	if logErr != nil {
		logger = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
		logger.Warn("Failed to open rolling log file; falling back to stdout only", "log_file", logPath, "err", logErr)
		logPath = ""
	} else {
		defer closer.Close()
	}

	if cfgErr != nil {
		logger.Error("Daemon configuration error", "err", cfgErr)
		if closer != nil {
			_ = closer.Close()
		}
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	autoStart := autoStartEnabled(cfg)
	obsClient := obs.NewClient(cfg.OBSWsURL, cfg.OBSWsPassword, logger)
	obsClient.SetAutoStartRecording(autoStart)
	obsClient.SetTargetChunkMinutes(cfg.DVRChunkMinutes)

	dvr := media.NewDVRManager(
		cfg.DVRDir,
		time.Duration(cfg.DVRRetentionHours)*time.Hour,
		filepath.Join(cfg.DataDir, "clips"),
		filepath.Join(cfg.DataDir, "sprites"),
		filepath.Join(cfg.DataDir, "tmp"),
		filepath.Join(cfg.DataDir, "tracked-dvr-chunks.json"),
		cfg.FFmpegPath,
		cfg.FFprobePath,
		logger,
	)

	// Restore last detected OBS directory if stored locally.
	cachedDirPath := filepath.Join(cfg.DataDir, "obs-record-dir.txt")
	if raw, err := os.ReadFile(cachedDirPath); err == nil {
		dvr.SetDetectedDir(strings.TrimSpace(string(raw)))
	}

	ytUploader := youtube.NewUploader()

	daemonCfg := daemon.Config{
		ServerURL:        cfg.ServerURL,
		CabToken:         cfg.CabToken,
		DaemonVersion:    version,
		ReleaseRepo:      cfg.GitHubRepo,
		UploadWorkers:    cfg.UploadWorkers,
		DVRChunkInterval: time.Duration(cfg.DVRChunkMinutes) * time.Minute,
		Logger:           logger,
	}
	if !*disableAutoSync {
		taskName := strings.TrimSpace(*taskNameFlag)
		daemonCfg.ApplyUpdate = func(updateCtx context.Context, repo, targetTag string) error {
			u := &updater.Updater{
				Repo:           repo,
				CurrentVersion: version,
				AssetPrefix:    "stream-cab-daemon",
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
		daemonCfg.OnUpdated = func(targetTag string) {
			scheduleSelfRestart(taskName, logger)
			stop()
		}
	}

	daemonCfg.DataDir = cfg.DataDir
	dm := daemon.New(daemonCfg, obsClient, dvr, ytUploader)

	obsClient.OnRecordDirectory(func(dir string) {
		dvr.SetDetectedDir(dir)
		if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
			logger.Warn("Failed to create daemon data directory", "dir", cfg.DataDir, "err", err)
		} else if err := os.WriteFile(cachedDirPath, []byte(dir+"\n"), 0o644); err != nil {
			logger.Warn("Failed to cache OBS record directory", "path", cachedDirPath, "err", err)
		}
		dm.NotifyDVRChanged()
	})
	obsClient.OnRecordChunkClosed(func(path string) {
		dvr.TrackChunk(path)
		dm.NotifyDVRChanged()
	})

	go obsClient.Run(ctx)

	logger.Info("Stream Cab Daemon started",
		"version", version,
		"server_url", cfg.ServerURL,
		"obs_ws_url", cfg.OBSWsURL,
		"dvr_dir", dvr.Dir(),
		"dvr_retention_hours", cfg.DVRRetentionHours,
		"dvr_chunk_minutes", cfg.DVRChunkMinutes,
		"auto_start_recording", autoStart,
		"log_file", logPath,
		"log_level", logLevel.String(),
		"auto_sync", !*disableAutoSync,
		"task_name", *taskNameFlag,
	)

	dm.Run(ctx)
}

func printOBSProfileDiff(report obs.DVRProfileReport) {
	name := report.ProfileName
	if name == "" {
		name = "(active)"
	}
	fmt.Printf("\nActive OBS profile: %s\n", name)
	fmt.Println("Recommended Stream Cab DVR settings to update:")
	for _, ch := range report.Changes {
		fmt.Printf("  - %-44s %s  ->  %s\n", ch.Label+":", ch.Current, ch.Desired)
	}
}

func printOBSConfigureResult(res obs.ConfigureDVRResult) {
	fmt.Printf("Applied %d OBS profile setting(s)", len(res.Applied))
	if res.ProfileName != "" {
		fmt.Printf(" to profile %q", res.ProfileName)
	}
	fmt.Println(".")
	if res.RequiresOBSRestart {
		fmt.Println("\nIMPORTANT: Output Mode was switched from Simple to Advanced.")
		fmt.Println("Please restart OBS Studio once so the new MKV + Automatic File Splitting settings take effect.")
	} else if res.RestartedRecording {
		fmt.Println("OBS recording was restarted so the new settings are active immediately.")
	}
}

func runConfigureOBS(args []string) error {
	fs := flag.NewFlagSet("configure-obs", flag.ContinueOnError)
	configPath := fs.String("config", "", "Path to daemon.json (defaults to ./daemon.json if present)")
	wsURLFlag := fs.String("obs-ws-url", "", "OBS WebSocket URL override")
	wsPasswordFlag := fs.String("obs-ws-password", "", "OBS WebSocket password override")
	chunkMinutesFlag := fs.Int("chunk-minutes", 0, "DVR chunk split interval in minutes (defaults to daemon.json or 5)")
	recordDirFlag := fs.String("record-dir", "", "Optional recording output directory override")
	yesFlag := fs.Bool("yes", false, "Apply changes without prompting")
	yFlag := fs.Bool("y", false, "Shorthand for -yes")
	checkOnly := fs.Bool("check", false, "Inspect OBS settings only; exit non-zero if changes are needed")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := loadOBSConnectionSettings(*configPath)
	if err != nil {
		return err
	}
	wsURL := strings.TrimSpace(*wsURLFlag)
	if wsURL == "" {
		wsURL = strings.TrimSpace(cfg.OBSWsURL)
	}
	wsPassword := *wsPasswordFlag
	if wsPassword == "" {
		wsPassword = cfg.OBSWsPassword
	}
	chunkMins := *chunkMinutesFlag
	if chunkMins <= 0 {
		chunkMins = cfg.DVRChunkMinutes
	}
	if chunkMins <= 0 {
		chunkMins = 5
	}
	recordDir := strings.TrimSpace(*recordDirFlag)
	if recordDir == "" {
		recordDir = strings.TrimSpace(cfg.DVRDir)
	}

	// If password is still empty or URL is unset, try auto-detecting from obs-websocket config.json.
	if wsURL == "" || wsPassword == "" {
		if obsPath := obs.DefaultWebSocketConfigPath(); obsPath != "" {
			if wsCfg, readErr := obs.ReadWebSocketConfig(obsPath); readErr == nil && wsCfg.Exists && wsCfg.ServerEnabled {
				if wsURL == "" || wsURL == "ws://127.0.0.1:4455" {
					wsURL = fmt.Sprintf("ws://127.0.0.1:%d", wsCfg.ServerPort)
				}
				if wsPassword == "" && wsCfg.AuthRequired {
					wsPassword = wsCfg.ServerPassword
				}
			}
		}
	}
	if wsURL == "" {
		wsURL = fmt.Sprintf("ws://127.0.0.1:%d", obs.DefaultWebSocketPort)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client, closeFn, err := obs.ConnectOnce(ctx, wsURL, wsPassword, nil)
	if err != nil {
		return fmt.Errorf("connect to OBS at %s: %w", wsURL, err)
	}
	defer closeFn()

	report, err := client.InspectDVRProfile(ctx, chunkMins, recordDir)
	if err != nil {
		return fmt.Errorf("inspect OBS profile: %w", err)
	}
	if len(report.Changes) == 0 {
		name := report.ProfileName
		if name == "" {
			name = "(active)"
		}
		fmt.Printf("✓ OBS profile %q is already configured for Stream Cab MKV DVR.\n", name)
		return nil
	}

	printOBSProfileDiff(report)
	if *checkOnly {
		return errors.New("OBS profile needs configuration")
	}

	apply := *yesFlag || *yFlag
	if !apply {
		r := bufio.NewReader(os.Stdin)
		apply = promptYesNo(r, "Apply these OBS settings now?", true)
	}
	if !apply {
		fmt.Println("No changes applied.")
		return nil
	}

	res, err := client.ConfigureDVRProfile(ctx, obs.ConfigureDVROptions{
		ChunkMinutes:     chunkMins,
		RecordDir:        recordDir,
		RestartRecording: autoStartEnabled(cfg),
	})
	if err != nil {
		return err
	}
	printOBSConfigureResult(res)
	return nil
}

func runDaemonSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	configPath := fs.String("config", "daemon.json", "Path to non-secret daemon.json")
	defaultTaskName := "StreamCab-Daemon"
	if v := envOr("STREAM_CAB_TASK_NAME"); v != "" {
		defaultTaskName = strings.TrimSpace(v)
	}
	taskName := fs.String("task-name", defaultTaskName, "Windows Scheduled Task name to restart after saving ('' disables auto-restart)")
	noRestart := fs.Bool("no-restart", false, "Do not restart the Windows Scheduled Task after saving")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := defaultDaemonConfig()
	if raw, err := os.ReadFile(*configPath); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	if cfg.DVRRetentionHours <= 0 {
		cfg.DVRRetentionHours = 6
	}
	if cfg.DVRChunkMinutes <= 0 {
		cfg.DVRChunkMinutes = 5
	}

	vaultPath := filepath.Join(cfg.DataDir, "daemon-secrets.dpapi")
	vault := secrets.DefaultVault(vaultPath)
	var existing secrets.Bundle
	if secrets.NativeSupported() {
		if b, found, err := vault.Load(); err == nil && found {
			existing = b
		}
	}

	r := bufio.NewReader(os.Stdin)
	fmt.Println("=== Stream Cab Daemon Setup ===")
	if secrets.NativeSupported() {
		fmt.Printf("Secrets (cab_token, obs_ws_password) will be sealed with Windows DPAPI into %s\n", vaultPath)
		fmt.Println("Zero Google OAuth secrets or player refresh tokens are ever stored on this PC.")
	}
	fmt.Println()

	// Step A: Auto-detect or bootstrap OBS WebSocket settings from config.json.
	bundle := existing
	obsWSConfigured := false
	obsWroteConfigFile := false
	obsWSPath := obs.DefaultWebSocketConfigPath()
	if obsWSPath != "" {
		wsCfg, readErr := obs.ReadWebSocketConfig(obsWSPath)
		if readErr == nil && wsCfg.Exists && wsCfg.ServerEnabled {
			authLabel := "disabled"
			if wsCfg.AuthRequired {
				authLabel = "enabled (password loaded)"
			}
			fmt.Printf("Detected OBS WebSocket settings in %s\n", wsCfg.Path)
			fmt.Printf("  Port: %d · Auth: %s\n", wsCfg.ServerPort, authLabel)
			if promptYesNo(r, "Use auto-detected OBS WebSocket settings?", true) {
				cfg.OBSWsURL = fmt.Sprintf("ws://127.0.0.1:%d", wsCfg.ServerPort)
				if wsCfg.AuthRequired {
					bundle.OBSWsPassword = wsCfg.ServerPassword
				} else {
					bundle.OBSWsPassword = ""
				}
				obsWSConfigured = true
				fmt.Println()
			}
		} else if readErr == nil {
			obsStudioDir := filepath.Dir(filepath.Dir(filepath.Dir(obsWSPath)))
			if _, statErr := os.Stat(obsStudioDir); statErr == nil {
				fmt.Printf("OBS WebSocket is not enabled yet (%s).\n", obsWSPath)
				if promptYesNo(r, "Enable OBS WebSocket automatically in OBS config.json?", true) {
					skip := false
					if obs.IsOBSRunning() {
						fmt.Println("OBS Studio is currently running (it overwrites config.json when it closes).")
						fmt.Print("Please close OBS Studio, then press Enter (or type 'skip' to configure manually): ")
						line, _ := r.ReadString('\n')
						if strings.EqualFold(strings.TrimSpace(line), "skip") {
							skip = true
						}
					}
					if !skip {
						pw := existing.OBSWsPassword
						if pw == "" {
							gen, genErr := obs.GenerateWebSocketPassword()
							if genErr != nil {
								return genErr
							}
							pw = gen
						}
						if err := obs.WriteWebSocketConfig(obsWSPath, obs.DefaultWebSocketPort, pw); err != nil {
							fmt.Printf("  Warning: could not update %s (%v); falling back to manual entry.\n\n", obsWSPath, err)
						} else {
							cfg.OBSWsURL = fmt.Sprintf("ws://127.0.0.1:%d", obs.DefaultWebSocketPort)
							bundle.OBSWsPassword = pw
							obsWSConfigured = true
							obsWroteConfigFile = true
							fmt.Printf("Enabled OBS WebSocket on ws://127.0.0.1:%d with a generated password saved to your daemon vault.\n", obs.DefaultWebSocketPort)
							fmt.Println("Start (or restart) OBS Studio for the WebSocket server to activate.")
							fmt.Println()
						}
					}
				}
			}
		}
	}

	// Step B: Prompt core settings.
	cfg.ServerURL = promptText(r, "Stream Cab Server URL", cfg.ServerURL)
	if !obsWSConfigured {
		cfg.OBSWsURL = promptText(r, "OBS WebSocket URL", cfg.OBSWsURL)
	}

	bundle.CabToken = promptSecret(r, "Cab Daemon Token (from Admin UI)", existing.CabToken, true)
	if !obsWSConfigured {
		bundle.OBSWsPassword = promptSecret(r, "OBS WebSocket Password (blank if disabled)", existing.OBSWsPassword, false)
	}

	cfg.DVRRetentionHours = promptInt(r, "DVR local retention in hours", cfg.DVRRetentionHours, 1)
	cfg.DVRChunkMinutes = promptInt(r, "DVR chunk split interval in minutes", cfg.DVRChunkMinutes, 1)
	cfg.AutoStartRecording = boolPtr(promptYesNo(r, "Auto-start OBS Recording when connected?", autoStartEnabled(cfg)))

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
		fmt.Printf("\nSaved daemon config to %s (mode 0600).\n", *configPath)
	}

	// Step C: Live OBS DVR profile inspection & configuration.
	obsConfiguredLive := false
	if !obsWroteConfigFile {
		connCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		client, closeFn, connErr := obs.ConnectOnce(connCtx, cfg.OBSWsURL, bundle.OBSWsPassword, nil)
		cancel()
		if connErr == nil {
			func() {
				defer closeFn()
				opCtx, opCancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer opCancel()
				report, inspErr := client.InspectDVRProfile(opCtx, cfg.DVRChunkMinutes, cfg.DVRDir)
				if inspErr != nil {
					fmt.Printf("\nCould not inspect OBS profile (%v).\n", inspErr)
					return
				}
				obsConfiguredLive = true
				if len(report.Changes) == 0 {
					name := report.ProfileName
					if name == "" {
						name = "(active)"
					}
					fmt.Printf("\n✓ OBS profile %q is already configured for Stream Cab MKV DVR!\n", name)
					return
				}
				printOBSProfileDiff(report)
				if promptYesNo(r, "Apply these OBS DVR settings automatically now?", true) {
					res, cfgErr := client.ConfigureDVRProfile(opCtx, obs.ConfigureDVROptions{
						ChunkMinutes:     cfg.DVRChunkMinutes,
						RecordDir:        cfg.DVRDir,
						RestartRecording: autoStartEnabled(cfg),
					})
					if cfgErr != nil {
						fmt.Printf("  Warning: failed to apply OBS settings: %v\n", cfgErr)
						return
					}
					printOBSConfigureResult(res)
				}
			}()
		}
	}

	// Step D: Restart Windows Scheduled Task if enabled.
	if !*noRestart && restartTaskIfExists(*taskName) {
		fmt.Printf("Restarted Windows Scheduled Task %q with updated settings.\n", *taskName)
	}

	if !obsConfiguredLive {
		fmt.Println("\nOBS Studio is not reachable right now. Once OBS is open, run:")
		fmt.Println("  stream-cab-daemon.exe configure-obs")
		fmt.Println("\n(Or configure manually: Settings → Output → Advanced → Recording Format: .mkv + Automatic File Splitting by Time)")
	}
	fmt.Println("\nDaemon setup complete!")
	return nil
}

func runDaemonSelfUpdate(args []string) error {
	fs := flag.NewFlagSet("self-update", flag.ContinueOnError)
	repo := fs.String("repo", "kevinmost/stream-cab", "GitHub owner/repo")
	tag := fs.String("tag", "", "Exact GitHub release tag to install (e.g. v0.6.0; defaults to latest)")
	restartTask := fs.String("restart-task", "", "Windows Scheduled Task name to restart after updating")
	if err := fs.Parse(args); err != nil {
		return err
	}

	u := &updater.Updater{
		Repo:           *repo,
		CurrentVersion: version,
		AssetPrefix:    "stream-cab-daemon",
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
	fmt.Printf("Updated stream-cab-daemon: %s -> %s\n", res.CurrentVersion, res.LatestVersion)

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

func promptInt(r *bufio.Reader, label string, def, minVal int) int {
	for {
		fmt.Printf("%s [%d]: ", label, def)
		line, _ := r.ReadString('\n')
		val := strings.TrimSpace(line)
		if val == "" {
			return def
		}
		n, err := strconv.Atoi(val)
		if err != nil || n < minVal {
			fmt.Printf("  Please enter a whole number >= %d.\n", minVal)
			continue
		}
		return n
	}
}

func promptYesNo(r *bufio.Reader, label string, def bool) bool {
	hint := "Y/n"
	if !def {
		hint = "y/N"
	}
	for {
		fmt.Printf("%s [%s]: ", label, hint)
		line, _ := r.ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			return def
		case "y", "yes":
			return true
		case "n", "no":
			return false
		default:
			fmt.Println("  Please enter y or n.")
		}
	}
}

func promptSecret(r *bufio.Reader, label, existing string, required bool) string {
	for {
		if existing != "" {
			if required {
				fmt.Printf("%s [Enter to keep existing]: ", label)
			} else {
				fmt.Printf("%s [Enter to keep existing, '-' to clear]: ", label)
			}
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
		if !required && existing != "" && val == "-" {
			return ""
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

func envOr(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}
