package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudserver"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/logging"
)

var version = "dev"

func main() {
	logLevel := logging.ParseLevel(os.Getenv("LOG_LEVEL"))
	logger := logging.NewCloudLogger(os.Stdout, logLevel)

	port := envOr("PORT", "8080")
	publicBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/")
	if publicBaseURL == "" {
		publicBaseURL = "http://localhost:" + port
	}
	googleClientID := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID"))
	googleClientSecret := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET"))
	if googleClientID == "" || googleClientSecret == "" {
		logger.Warn("Google OAuth credentials not configured yet; starting in setup-pending mode")
	}

	dataDir := envOr("DATA_DIR", "./data-server")
	encKeyHex := strings.TrimSpace(os.Getenv("ENCRYPTION_KEY_HEX"))
	key, err := crypto.LoadOrCreateKey(encKeyHex, filepath.Join(dataDir, "secret.key"))
	if err != nil {
		logger.Error("Failed to initialize token encryption key", "err", err)
		os.Exit(1)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		logger.Error("Failed to initialize AES-GCM cipher", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	backend := strings.ToLower(strings.TrimSpace(os.Getenv("STORE_BACKEND")))
	gcpProject := strings.TrimSpace(os.Getenv("GCP_PROJECT_ID"))
	if backend == "" {
		if gcpProject != "" {
			backend = "firestore"
		} else {
			backend = "sqlite"
		}
	}

	var st cloudstore.Store
	switch backend {
	case "firestore":
		if gcpProject == "" {
			logger.Error("GCP_PROJECT_ID is required when STORE_BACKEND=firestore")
			os.Exit(1)
		}
		fsDB := strings.TrimSpace(os.Getenv("FIRESTORE_DATABASE_ID"))
		st, err = cloudstore.OpenFirestore(ctx, gcpProject, fsDB, box)
		if err != nil {
			logger.Error("Failed to open Firestore", "err", err)
			os.Exit(1)
		}
	case "sqlite":
		st, err = cloudstore.OpenSQLite(filepath.Join(dataDir, "cloud.db"), box)
		if err != nil {
			logger.Error("Failed to open SQLite store", "err", err)
			os.Exit(1)
		}
	default:
		logger.Error("Unsupported STORE_BACKEND (expected firestore or sqlite)", "backend", backend)
		os.Exit(1)
	}
	defer st.Close()

	var blobs cloudstore.BlobStore
	r2AccountID := strings.TrimSpace(os.Getenv("R2_ACCOUNT_ID"))
	r2AccessKey := strings.TrimSpace(os.Getenv("R2_ACCESS_KEY_ID"))
	r2SecretKey := strings.TrimSpace(os.Getenv("R2_SECRET_ACCESS_KEY"))
	r2Endpoint := strings.TrimSpace(os.Getenv("R2_ENDPOINT"))
	r2Bucket := envOr("R2_BUCKET", "stream-cab-previews")
	r2Configured := false
	if r2AccountID != "" && r2AccessKey != "" && r2SecretKey != "" {
		blobs, err = cloudstore.OpenR2(cloudstore.R2Config{
			AccountID:       r2AccountID,
			Bucket:          r2Bucket,
			AccessKeyID:     r2AccessKey,
			SecretAccessKey: r2SecretKey,
			Endpoint:        r2Endpoint,
		})
		if err != nil {
			logger.Error("Failed to initialize R2 blob store", "bucket", r2Bucket, "err", err)
			os.Exit(1)
		}
		r2Configured = true
	} else {
		if backend == "firestore" {
			logger.Warn("R2 credentials not configured; falling back to local disk blob store")
		}
		blobs, err = cloudstore.OpenDiskBlobStore(filepath.Join(dataDir, "blobs"))
		if err != nil {
			logger.Error("Failed to open disk blob store", "err", err)
			os.Exit(1)
		}
	}
	defer blobs.Close()

	rawSuperAdmins := strings.TrimSpace(os.Getenv("SUPER_ADMIN_EMAILS"))
	if rawSuperAdmins == "" {
		rawSuperAdmins = os.Getenv("ADMIN_EMAILS")
	}
	var superAdmins []string
	if rawSuperAdmins != "" {
		superAdmins = strings.Split(rawSuperAdmins, ",")
	}

	secureCookies := strings.HasPrefix(strings.ToLower(publicBaseURL), "https://")
	if v := os.Getenv("COOKIE_SECURE"); v != "" {
		if b, parseErr := strconv.ParseBool(v); parseErr == nil {
			secureCookies = b
		}
	}

	releaseRepo := envOr("GITHUB_REPO", "kevinmost/stream-cab")
	signingSum := sha256.Sum256(key)

	googleClient := auth.NewGoogleClient(googleClientID, googleClientSecret, publicBaseURL+"/auth/google/callback")
	srv := cloudserver.New(st, blobs, googleClient, cloudserver.Config{
		SuperAdmins:    superAdmins,
		PublicBaseURL:  publicBaseURL,
		SigningSecret:  signingSum[:],
		SessionTTL:     90 * 24 * time.Hour,
		SecureCookies:  secureCookies,
		ReplayMaxAge:   time.Duration(envInt("REPLAY_MAX_AGE_HOURS", 48)) * time.Hour,
		ReplayMaxFiles: envInt("REPLAY_MAX_FILES", 20),
		IdlePollSec:    envInt("DAEMON_IDLE_POLL_SEC", 15),
		ActivePollSec:  envInt("DAEMON_ACTIVE_POLL_SEC", 2),
		Logger:         logger,
		ServerVersion:  version,
		ReleaseRepo:    releaseRepo,
	})

	httpSrv := &http.Server{
		Addr:              ":" + port,
		Handler:           logging.HTTPMiddleware(logger, srv),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	logger.Info("Stream Cab server listening",
		"version", version,
		"port", port,
		"backend", backend,
		"r2_configured", r2Configured,
		"public_url", publicBaseURL,
		"super_admins", len(cloudstore.NormalizeEmails(superAdmins)),
		"log_level", logLevel.String(),
	)

	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("HTTP server failed", "err", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}
