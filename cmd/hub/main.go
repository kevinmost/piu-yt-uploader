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

	"github.com/kevinmost/stream-cab/internal/hub"
	"github.com/kevinmost/stream-cab/internal/logging"
)

var version = "dev"

func main() {
	logger := logging.NewCloudLogger(os.Stdout, logging.ParseLevel(os.Getenv("LOG_LEVEL")))

	port := envOr("PORT", "8080")
	adminBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("ADMIN_BASE_URL")), "/")
	if adminBaseURL == "" {
		adminBaseURL = strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/")
	}
	if adminBaseURL == "" {
		adminBaseURL = "http://localhost:" + port
	}
	usersBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("USERS_BASE_URL")), "/")
	if usersBaseURL == "" {
		usersBaseURL = adminBaseURL
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hostProjectID := strings.TrimSpace(os.Getenv("HOST_GCP_PROJECT_ID"))
	firestoreDB := strings.TrimSpace(os.Getenv("FIRESTORE_DATABASE_ID"))

	var (
		directory        hub.DirectoryStore
		directoryBackend string
		err              error
	)
	if hostProjectID != "" {
		directory, err = hub.OpenFirestoreDirectory(ctx, hostProjectID, firestoreDB)
		if err != nil {
			logger.Error("Failed to open Firestore directory", "project_id", hostProjectID, "database_id", firestoreDB, "err", err)
			os.Exit(1)
		}
		directoryBackend = "firestore"
	} else {
		directory = hub.NewMemoryDirectoryStore()
		directoryBackend = "memory"
		logger.Warn("HOST_GCP_PROJECT_ID not set; using in-memory slug directory (ephemeral)")
	}
	defer func() {
		if cerr := directory.Close(); cerr != nil {
			logger.Warn("Error closing directory store", "err", cerr)
		}
	}()

	cid := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID"))
	csec := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET"))
	if cid == "" || csec == "" {
		logger.Warn("Hub Google OAuth credentials not set; /deploy sign-in will return 503 until configured")
	}

	srv, err := hub.NewServer(hub.Config{
		Version:            version,
		UsersBaseURL:       usersBaseURL,
		AdminBaseURL:       adminBaseURL,
		HubAdminEmails:     splitCSV(os.Getenv("HUB_ADMIN_EMAILS")),
		Directory:          directory,
		GoogleClientID:     cid,
		GoogleClientSecret: csec,
		GitHubRepo:         envOr("GITHUB_REPO", "kevinmost/stream-cab"),
		DefaultRegion:      envOr("DEFAULT_REGION", "us-central1"),
		Logger:             logger,
	})
	if err != nil {
		logger.Error("Failed to initialize hub server", "err", err)
		os.Exit(1)
	}

	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           logging.HTTPMiddleware(logger, srv),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// WriteTimeout is 0 to allow long-lived SSE progress streams during Cloud Run deploys.
		WriteTimeout: 0,
		IdleTimeout:  2 * time.Minute,
	}

	go func() {
		logger.Info("Stream Cab hub listening",
			"addr", httpServer.Addr,
			"users_url", usersBaseURL,
			"admin_url", adminBaseURL,
			"directory_backend", directoryBackend,
			"version", version,
		)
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

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}
