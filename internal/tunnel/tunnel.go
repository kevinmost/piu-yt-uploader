package tunnel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const defaultDownloadBase = "https://github.com/cloudflare/cloudflared/releases/latest/download"

// Supervisor manages an embedded/auto-downloaded cloudflared tunnel child process.
type Supervisor struct {
	Token           string
	BinaryPath      string
	BinDir          string
	DownloadBaseURL string
	HTTPClient      *http.Client
	Logger          *slog.Logger
}

// EnsureBinary resolves cloudflared from BinaryPath, PATH, BinDir, or auto-downloads the
// official Cloudflare release into BinDir.
func (s *Supervisor) EnsureBinary(ctx context.Context) (string, error) {
	if s.BinaryPath != "" {
		if _, err := os.Stat(s.BinaryPath); err == nil {
			return s.BinaryPath, nil
		}
		return "", fmt.Errorf("configured cloudflared_path %q not found", s.BinaryPath)
	}

	if found, err := exec.LookPath("cloudflared"); err == nil {
		return found, nil
	}

	localBin := filepath.Join(s.BinDir, localBinaryName(runtime.GOOS))
	if info, err := os.Stat(localBin); err == nil && !info.IsDir() && info.Size() > 0 {
		return localBin, nil
	}

	return s.downloadBinary(ctx, localBin)
}

func (s *Supervisor) downloadBinary(ctx context.Context, dstPath string) (string, error) {
	asset, err := releaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	base := s.DownloadBaseURL
	if base == "" {
		base = defaultDownloadBase
	}
	url := strings.TrimRight(base, "/") + "/" + asset

	logger := s.logger()
	logger.Info("Downloading cloudflared binary", "url", url, "dest", dstPath)

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return "", fmt.Errorf("create bin dir: %w", err)
	}

	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download cloudflared from %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download cloudflared HTTP %d from %s", resp.StatusCode, url)
	}

	tmp := dstPath + ".download"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", fmt.Errorf("create temp cloudflared binary: %w", err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", fmt.Errorf("write cloudflared binary: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("install cloudflared binary: %w", err)
	}
	logger.Info("Downloaded cloudflared binary", "path", dstPath)
	return dstPath, nil
}

// Run supervises cloudflared until ctx is canceled. If Token is empty, it returns immediately.
func (s *Supervisor) Run(ctx context.Context) {
	if strings.TrimSpace(s.Token) == "" {
		return
	}
	logger := s.logger()

	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		bin, err := s.EnsureBinary(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Error("Failed to prepare cloudflared binary", "err", err, "retry_in", backoff)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		started := time.Now()
		err = s.runOnce(ctx, bin)
		if ctx.Err() != nil {
			logger.Info("Stopped managed cloudflared tunnel")
			return
		}

		// Reset backoff if cloudflared stayed healthy for at least a minute.
		if time.Since(started) > time.Minute {
			backoff = 2 * time.Second
		}
		logger.Warn("Managed cloudflared tunnel exited unexpectedly", "err", err, "retry_in", backoff)
		if !sleepCtx(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (s *Supervisor) runOnce(ctx context.Context, bin string) error {
	logger := s.logger()
	cmd := exec.CommandContext(ctx, bin, "tunnel", "--no-autoupdate", "run")
	// Pass token via environment variable rather than CLI flags so it isn't visible in process listings.
	cmd.Env = append(os.Environ(), "TUNNEL_TOKEN="+s.Token)
	configurePlatformCmd(cmd)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}

	logger.Info("Starting managed cloudflared tunnel", "binary", bin)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start cloudflared: %w", err)
	}

	releaseGuard, guardErr := attachProcessGuard(cmd.Process)
	if guardErr != nil {
		logger.Warn("Could not attach OS process guard to cloudflared", "err", guardErr)
	}
	if releaseGuard != nil {
		defer releaseGuard()
	}

	go pipeLogs(stdout, logger)
	go pipeLogs(stderr, logger)

	return cmd.Wait()
}

func pipeLogs(r io.Reader, logger *slog.Logger) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			logger.Info("cloudflared", "msg", line)
		}
	}
}

func (s *Supervisor) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func localBinaryName(goos string) string {
	if goos == "windows" {
		return "cloudflared.exe"
	}
	return "cloudflared"
}

func releaseAssetName(goos, goarch string) (string, error) {
	switch goos {
	case "windows":
		switch goarch {
		case "amd64":
			return "cloudflared-windows-amd64.exe", nil
		case "386":
			return "cloudflared-windows-386.exe", nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "cloudflared-linux-amd64", nil
		case "arm64":
			return "cloudflared-linux-arm64", nil
		}
	}
	return "", errors.New("automatic cloudflared download is unsupported on " + goos + "/" + goarch + " (install cloudflared manually and set cloudflared_path)")
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
