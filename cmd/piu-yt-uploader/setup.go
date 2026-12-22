package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/kevinmost/piu-yt-uploader/internal/config"
	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
	"github.com/kevinmost/piu-yt-uploader/internal/secrets"
	"github.com/kevinmost/piu-yt-uploader/internal/tunnel"
	"github.com/kevinmost/piu-yt-uploader/internal/updater"
)

func runSetup(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	configPath := fs.String("config", "config.json", "Path to non-secret config.json")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := config.Default()
	if raw, err := os.ReadFile(*configPath); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	if cfg.PublicBaseURL == "http://localhost:8080" {
		cfg.PublicBaseURL = ""
	}

	vault := secrets.DefaultVault(cfg.SecretsVaultPath())
	var existing secrets.Bundle
	if secrets.NativeSupported() {
		if b, found, err := vault.Load(); err == nil && found {
			existing = b
		}
	}

	reader := bufio.NewReader(os.Stdin)
	fmt.Println("=== PIU Replay Uploader Setup ===")
	if secrets.NativeSupported() {
		fmt.Printf("Secrets will be encrypted with Windows DPAPI into %s\n", cfg.SecretsVaultPath())
		fmt.Printf("Non-secret settings will be saved to %s\n\n", *configPath)
	} else {
		fmt.Println("Note: Windows DPAPI is only available on Windows; secrets will be written to config.json on this OS.")
		fmt.Println()
	}

	cfg.PublicBaseURL = promptText(reader, "Public URL (e.g. https://piu-yt.example.com)", cfg.PublicBaseURL)
	cfg.OBSWsURL = promptText(reader, "OBS WebSocket URL", cfg.OBSWsURL)

	bundle := existing
	bundle.GoogleClientID = promptSecret(reader, "Google OAuth Client ID", existing.GoogleClientID, true)
	bundle.GoogleClientSecret = promptSecret(reader, "Google OAuth Client Secret", existing.GoogleClientSecret, true)
	bundle.OBSWsPassword = promptSecret(reader, "OBS WebSocket Password (blank if disabled)", existing.OBSWsPassword, false)
	bundle.CloudflareTunnelToken = promptSecret(reader, "Cloudflare Tunnel Token (blank to manage cloudflared separately)", existing.CloudflareTunnelToken, false)

	// Ensure a 32-byte AES-256-GCM DB encryption key is sealed inside the vault too.
	if bundle.EncryptionKeyHex == "" {
		rawKey, err := crypto.LoadOrCreateKey("", cfg.KeyPath())
		if err != nil {
			return fmt.Errorf("generate DB encryption key: %w", err)
		}
		bundle.EncryptionKeyHex = hex.EncodeToString(rawKey)
	}

	if secrets.NativeSupported() {
		if err := vault.Save(bundle); err != nil {
			return err
		}
		// Remove any legacy plaintext key file now that the key is sealed in DPAPI.
		_ = os.Remove(cfg.KeyPath())
		if err := config.SavePublicConfig(*configPath, cfg); err != nil {
			return fmt.Errorf("write %s: %w", *configPath, err)
		}
		fmt.Printf("\nSaved encrypted secrets to %s (Windows DPAPI, user-scoped).\n", cfg.SecretsVaultPath())
		fmt.Printf("Saved non-secret settings to %s.\n", *configPath)
	} else {
		cfg.GoogleClientID = bundle.GoogleClientID
		cfg.GoogleClientSecret = bundle.GoogleClientSecret
		cfg.OBSWsPassword = bundle.OBSWsPassword
		cfg.CloudflareTunnelToken = bundle.CloudflareTunnelToken
		cfg.EncryptionKeyHex = bundle.EncryptionKeyHex
		raw, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*configPath, append(raw, '\n'), 0o600); err != nil {
			return err
		}
		fmt.Printf("\nSaved config to %s (mode 0600).\n", *configPath)
	}

	if bundle.CloudflareTunnelToken != "" {
		fmt.Println("\nEnsuring cloudflared binary is available…")
		sup := &tunnel.Supervisor{
			Token:  bundle.CloudflareTunnelToken,
			BinDir: cfg.BinDir(),
			Logger: logger,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if bin, err := sup.EnsureBinary(ctx); err != nil {
			fmt.Printf("Warning: could not pre-download cloudflared (%v); will retry on server startup.\n", err)
		} else {
			fmt.Printf("cloudflared ready at %s\n", bin)
		}
	}

	fmt.Printf("\nGoogle OAuth Authorized Redirect URI to configure:\n  %s\n\n", strings.TrimRight(cfg.PublicBaseURL, "/")+"/auth/google/callback")
	fmt.Println("Setup complete!")
	return nil
}

func runSelfUpdate(args []string) error {
	fs := flag.NewFlagSet("self-update", flag.ContinueOnError)
	repo := fs.String("repo", "kevinmost/piu-yt-uploader", "GitHub owner/repo")
	restartTask := fs.String("restart-task", "", "Windows Scheduled Task name to restart after updating")
	if err := fs.Parse(args); err != nil {
		return err
	}

	u := &updater.Updater{
		Repo:           *repo,
		CurrentVersion: version,
		GitHubToken:    os.Getenv("GITHUB_TOKEN"),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	res, err := u.CheckAndUpdate(ctx)
	if err != nil {
		return err
	}
	if !res.Updated {
		fmt.Printf("Already up to date (%s).\n", res.CurrentVersion)
		return nil
	}

	fmt.Printf("Updated piu-yt-uploader: %s -> %s\n", res.CurrentVersion, res.LatestVersion)

	if *restartTask != "" && runtime.GOOS == "windows" {
		fmt.Printf("Restarting Windows Scheduled Task %q…\n", *restartTask)
		_ = exec.Command("schtasks", "/End", "/TN", *restartTask).Run()
		time.Sleep(1500 * time.Millisecond)
		if out, err := exec.Command("schtasks", "/Run", "/TN", *restartTask).CombinedOutput(); err != nil {
			return fmt.Errorf("failed to start task %q: %w (%s)", *restartTask, err, strings.TrimSpace(string(out)))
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
