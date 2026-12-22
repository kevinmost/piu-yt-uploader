package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const defaultAPIBase = "https://api.github.com"

var validTagRe = regexp.MustCompile(`^v[0-9A-Za-z._-]+$`)

// IsValidTag returns true when tag looks like a safe GitHub release tag (e.g. "v0.3.0").
func IsValidTag(tag string) bool {
	if !validTagRe.MatchString(tag) {
		return false
	}
	return !strings.Contains(tag, "..")
}

// Updater checks GitHub Releases, verifies SHA-256 checksums, and swaps the running binary safely on Windows/Unix.
type Updater struct {
	Repo           string // "owner/repo"
	CurrentVersion string
	AssetPrefix    string // Defaults to "piu-yt-uploader"
	ExecutablePath string
	GitHubToken    string // Optional, only needed for private repositories.
	APIBaseURL     string // Overridable for tests.
	HTTPClient     *http.Client
}

// Result describes the outcome of a self-update check.
type Result struct {
	Updated        bool
	CurrentVersion string
	LatestVersion  string
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		URL                string `json:"url"`
	} `json:"assets"`
}

// FetchLatestTag returns the tag_name of the repository's latest GitHub Release.
func (u *Updater) FetchLatestTag(ctx context.Context) (string, error) {
	if u.Repo == "" {
		return "", errors.New("github repo is required")
	}
	rel, err := u.fetchLatestRelease(ctx)
	if err != nil {
		return "", err
	}
	return rel.TagName, nil
}

// CheckAndUpdate fetches the latest GitHub Release and replaces ExecutablePath if a newer tag exists.
func (u *Updater) CheckAndUpdate(ctx context.Context) (Result, error) {
	if u.Repo == "" {
		return Result{}, errors.New("github repo is required")
	}
	rel, err := u.fetchLatestRelease(ctx)
	if err != nil {
		return Result{}, err
	}
	return u.applyRelease(ctx, rel)
}

// UpdateToTag fetches the exact GitHub Release matching tag and replaces ExecutablePath if different from CurrentVersion.
func (u *Updater) UpdateToTag(ctx context.Context, tag string) (Result, error) {
	if u.Repo == "" {
		return Result{}, errors.New("github repo is required")
	}
	if !IsValidTag(tag) {
		return Result{}, fmt.Errorf("invalid release tag %q", tag)
	}
	if tag == u.CurrentVersion {
		return Result{
			Updated:        false,
			CurrentVersion: u.CurrentVersion,
			LatestVersion:  tag,
		}, nil
	}
	rel, err := u.fetchReleaseByTag(ctx, tag)
	if err != nil {
		return Result{}, err
	}
	if rel.TagName == "" {
		rel.TagName = tag
	}
	return u.applyRelease(ctx, rel)
}

func (u *Updater) applyRelease(ctx context.Context, rel githubRelease) (Result, error) {
	res := Result{
		CurrentVersion: u.CurrentVersion,
		LatestVersion:  rel.TagName,
	}
	if rel.TagName == "" || rel.TagName == u.CurrentVersion {
		return res, nil
	}

	exePath := u.ExecutablePath
	if exePath == "" {
		var err error
		exePath, err = os.Executable()
		if err != nil {
			return res, fmt.Errorf("resolve executable path: %w", err)
		}
	}

	prefix := u.AssetPrefix
	if prefix == "" {
		prefix = "piu-yt-uploader"
	}
	assetName, err := releaseAssetName(prefix, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return res, err
	}

	var binURL, checksumURL string
	for _, a := range rel.Assets {
		dl := a.BrowserDownloadURL
		if u.GitHubToken != "" && a.URL != "" {
			// Private repo asset downloads use the API asset URL with Accept: application/octet-stream.
			dl = a.URL
		}
		switch a.Name {
		case assetName:
			binURL = dl
		case "checksums.txt":
			checksumURL = dl
		}
	}
	if binURL == "" {
		return res, fmt.Errorf("release %s does not contain asset %q", rel.TagName, assetName)
	}
	if checksumURL == "" {
		return res, fmt.Errorf("release %s is missing checksums.txt", rel.TagName)
	}

	checksumBytes, err := u.downloadBytes(ctx, checksumURL)
	if err != nil {
		return res, fmt.Errorf("download checksums.txt: %w", err)
	}
	expectedHash, err := parseChecksum(string(checksumBytes), assetName)
	if err != nil {
		return res, err
	}

	tmpPath := exePath + ".new"
	actualHash, err := u.downloadToFile(ctx, binURL, tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("download release binary: %w", err)
	}
	if !strings.EqualFold(actualHash, expectedHash) {
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", assetName, actualHash, expectedHash)
	}

	if err := swapExecutable(exePath, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}

	res.Updated = true
	return res, nil
}

// CleanupOldBinary removes any leftover .old executable left behind by a Windows self-update.
func CleanupOldBinary() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	_ = os.Remove(exe + ".old")
}

func swapExecutable(exePath, newPath string) error {
	oldPath := exePath + ".old"
	_ = os.Remove(oldPath)

	// On Windows, a running .exe cannot be overwritten directly, but it CAN be renamed out of the way.
	if err := os.Rename(exePath, oldPath); err != nil {
		return fmt.Errorf("stage current binary: %w", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		// Roll back so we never leave the host without an executable.
		_ = os.Rename(oldPath, exePath)
		return fmt.Errorf("install new binary: %w", err)
	}
	// Best-effort cleanup (succeeds immediately on Unix; cleaned up on next startup on Windows).
	_ = os.Remove(oldPath)
	return nil
}

func (u *Updater) fetchLatestRelease(ctx context.Context) (githubRelease, error) {
	base := u.APIBaseURL
	if base == "" {
		base = defaultAPIBase
	}
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(base, "/"), u.Repo)
	return u.fetchReleaseURL(ctx, endpoint)
}

func (u *Updater) fetchReleaseByTag(ctx context.Context, tag string) (githubRelease, error) {
	base := u.APIBaseURL
	if base == "" {
		base = defaultAPIBase
	}
	endpoint := fmt.Sprintf("%s/repos/%s/releases/tags/%s", strings.TrimRight(base, "/"), u.Repo, url.PathEscape(tag))
	return u.fetchReleaseURL(ctx, endpoint)
}

func (u *Updater) fetchReleaseURL(ctx context.Context, endpoint string) (githubRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "piu-yt-uploader")
	if u.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.GitHubToken)
	}

	resp, err := u.client().Do(req)
	if err != nil {
		return githubRelease{}, fmt.Errorf("fetch release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return githubRelease{}, fmt.Errorf("GitHub releases API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return githubRelease{}, fmt.Errorf("decode release JSON: %w", err)
	}
	return rel, nil
}

func (u *Updater) downloadBytes(ctx context.Context, url string) ([]byte, error) {
	resp, err := u.doDownload(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func (u *Updater) downloadToFile(ctx context.Context, url, dst string) (string, error) {
	resp, err := u.doDownload(ctx, url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (u *Updater) doDownload(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "piu-yt-uploader")
	if u.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.GitHubToken)
		req.Header.Set("Accept", "application/octet-stream")
	}
	resp, err := u.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("download HTTP %d from %s", resp.StatusCode, url)
	}
	return resp, nil
}

func (u *Updater) client() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func parseChecksum(content, filename string) (string, error) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			name := strings.TrimPrefix(fields[1], "*")
			if name == filename {
				return fields[0], nil
			}
		}
	}
	return "", fmt.Errorf("checksums.txt does not list %q", filename)
}

func releaseAssetName(prefix, goos, goarch string) (string, error) {
	switch goos {
	case "windows":
		if goarch == "amd64" {
			return prefix + "-windows-amd64.exe", nil
		}
	case "linux":
		if goarch == "amd64" {
			return prefix + "-linux-amd64", nil
		}
	}
	return "", fmt.Errorf("no prebuilt release asset for %s/%s", goos, goarch)
}
