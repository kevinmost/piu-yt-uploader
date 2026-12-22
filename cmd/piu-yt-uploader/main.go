package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/auth"
	"github.com/kevinmost/piu-yt-uploader/internal/config"
	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
	"github.com/kevinmost/piu-yt-uploader/internal/jobs"
	"github.com/kevinmost/piu-yt-uploader/internal/media"
	"github.com/kevinmost/piu-yt-uploader/internal/obs"
	"github.com/kevinmost/piu-yt-uploader/internal/store"
	"github.com/kevinmost/piu-yt-uploader/internal/tunnel"
	"github.com/kevinmost/piu-yt-uploader/internal/updater"
	"github.com/kevinmost/piu-yt-uploader/internal/web"
	"github.com/kevinmost/piu-yt-uploader/internal/youtube"
)

// Overridden at release build time via -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "setup":
			if err := runSetup(os.Args[2:], logger); err != nil {
				fmt.Fprintf(os.Stderr, "setup failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "self-update":
			if err := runSelfUpdate(os.Args[2:]); err != nil {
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

	configPath := flag.String("config", "", "Path to JSON config file (defaults to config.json if present)")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Error("Configuration error", "err", err)
		os.Exit(1)
	}

	key, err := crypto.LoadOrCreateKey(cfg.EncryptionKeyHex, cfg.KeyPath())
	if err != nil {
		logger.Error("Failed to initialize encryption key", "err", err)
		os.Exit(1)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		logger.Error("Failed to initialize cipher", "err", err)
		os.Exit(1)
	}

	st, err := store.Open(cfg.DBPath(), box)
	if err != nil {
		logger.Error("Failed to open SQLite database", "path", cfg.DBPath(), "err", err)
		os.Exit(1)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Periodically prune expired sessions.
	go func() {
		_ = st.PruneExpiredSessions(ctx)
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = st.PruneExpiredSessions(ctx)
			}
		}
	}()

	// Optional managed Cloudflare Tunnel daemon (auto-downloads and supervises cloudflared).
	if cfg.CloudflareTunnelToken != "" {
		sup := &tunnel.Supervisor{
			Token:      cfg.CloudflareTunnelToken,
			BinaryPath: cfg.CloudflaredPath,
			BinDir:     cfg.BinDir(),
			Logger:     logger,
		}
		go sup.Run(ctx)
	}

	googleClient := auth.NewGoogleClient(cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.RedirectURL())
	obsClient := obs.NewClient(cfg.OBSWsURL, cfg.OBSWsPassword, time.Duration(cfg.OBSSaveTimeoutSec)*time.Second, logger)
	trimmer := &media.Trimmer{
		FFmpegPath:     cfg.FFmpegPath,
		FFprobePath:    cfg.FFprobePath,
		MaxDurationSec: cfg.MaxDurationSec,
		TempDir:        cfg.TempDir(),
		Logger:         logger,
	}
	uploader := youtube.NewUploader()

	jobMgr := jobs.NewManager(
		st,
		googleClient,
		obsClient,
		trimmer,
		uploader,
		cfg.TitlePrefix,
		cfg.Location,
		cfg.UploadWorkers,
		logger,
	)
	obsClient.OnStatusChange(jobMgr.BroadcastOBSStatus)

	go obsClient.Run(ctx)
	jobMgr.Start(ctx)

	sessionTTL := time.Duration(cfg.SessionTTLDays) * 24 * time.Hour
	handler := web.NewServer(st, googleClient, jobMgr, obsClient, sessionTTL, cfg.UseSecureCookies(), logger)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// WriteTimeout intentionally omitted so /api/events SSE streams stay open.
	}

	go func() {
		<-ctx.Done()
		logger.Info("Shutting down HTTP server…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	logger.Info("PIU Replay Uploader listening",
		"version", version,
		"listen_addr", cfg.ListenAddr,
		"public_url", cfg.PublicBaseURL,
		"oauth_callback", cfg.RedirectURL(),
		"obs_ws_url", cfg.OBSWsURL,
		"managed_tunnel", cfg.CloudflareTunnelToken != "",
		"max_duration_sec", cfg.MaxDurationSec,
	)

	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("HTTP server failed", "err", err)
		os.Exit(1)
	}
}
