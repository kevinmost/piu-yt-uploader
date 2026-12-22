package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/installer"
	"github.com/kevinmost/piu-yt-uploader/internal/logging"
)

var version = "dev"

func main() {
	logger := logging.NewCloudLogger(os.Stdout, logging.ParseLevel(os.Getenv("LOG_LEVEL")))

	port := envOr("PORT", "8080")
	publicBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/")
	if publicBaseURL == "" {
		publicBaseURL = "http://localhost:" + port
	}

	cid := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID"))
	csec := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET"))
	if cid == "" || csec == "" {
		logger.Warn("Installer Google OAuth credentials not set; sign-in will return 503 until configured")
	}

	srv, err := installer.NewServer(installer.Config{
		Version:            version,
		PublicBaseURL:      publicBaseURL,
		GoogleClientID:     cid,
		GoogleClientSecret: csec,
		GitHubRepo:         envOr("GITHUB_REPO", "kevinmost/piu-yt-uploader"),
		DefaultRegion:      envOr("DEFAULT_REGION", "us-central1"),
		Logger:             logger,
	})
	if err != nil {
		logger.Error("Failed to initialize installer server", "err", err)
		os.Exit(1)
	}

	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// WriteTimeout is 0 to allow long-lived SSE progress streams during Cloud Run deploys.
		WriteTimeout: 0,
		IdleTimeout:  2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("PIU Replay Uploader installer listening", "addr", httpServer.Addr, "public_url", publicBaseURL, "version", version)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server failed", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
