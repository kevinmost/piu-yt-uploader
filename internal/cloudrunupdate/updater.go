package cloudrunupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/kevinmost/piu-yt-uploader/internal/updater"
)

const (
	defaultRunAPIBase    = "https://run.googleapis.com"
	defaultGitHubAPIBase = "https://api.github.com"
	defaultGitHubRepo    = "kevinmost/piu-yt-uploader"
	defaultARRepo        = "ghcr"
	defaultCacheTTL      = 5 * time.Minute
)

// Updater checks the latest GitHub release tag and rolls a Cloud Run service's
// container image to that exact tag via the Artifact Registry Remote Repository
// mirroring ghcr.io.
type Updater struct {
	ProjectID      string
	Region         string
	ServiceName    string
	ARRepo         string
	GitHubRepo     string
	CurrentVersion string

	RunAPIBase    string
	GitHubAPIBase string
	TokenSource   oauth2.TokenSource
	HTTPClient    *http.Client
	Logger        *slog.Logger
	CacheTTL      time.Duration
	Now           func() time.Time

	mu          sync.Mutex
	cachedTag   string
	cachedUntil time.Time
}

// ImageForTag returns the Artifact Registry remote-repo image URI for tag.
func (u *Updater) ImageForTag(tag string) string {
	arRepo := u.arRepo()
	repo := strings.ToLower(strings.TrimSpace(u.githubRepo()))
	return fmt.Sprintf("%s-docker.pkg.dev/%s/%s/%s:%s", u.Region, u.ProjectID, arRepo, repo, tag)
}

// CheckLatest returns the latest GitHub release tag, using an in-memory TTL cache
// unless force is true.
func (u *Updater) CheckLatest(ctx context.Context, force bool) (string, error) {
	now := u.now()
	if !force {
		u.mu.Lock()
		if u.cachedTag != "" && now.Before(u.cachedUntil) {
			tag := u.cachedTag
			u.mu.Unlock()
			return tag, nil
		}
		u.mu.Unlock()
	}

	gh := &updater.Updater{
		Repo:       u.githubRepo(),
		APIBaseURL: u.githubAPIBase(),
		HTTPClient: u.httpClient(),
	}
	tag, err := gh.FetchLatestTag(ctx)
	if err != nil {
		return "", err
	}

	ttl := u.CacheTTL
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	u.mu.Lock()
	u.cachedTag = tag
	u.cachedUntil = now.Add(ttl)
	u.mu.Unlock()
	return tag, nil
}

// ForceCheckLatest bypasses the cache and queries GitHub Releases directly.
func (u *Updater) ForceCheckLatest(ctx context.Context) (string, error) {
	return u.CheckLatest(ctx, true)
}

// UpdateToTag patches the Cloud Run service template to use the container image
// tagged with tag while preserving all existing env vars, secrets, scaling, and
// service account settings.
func (u *Updater) UpdateToTag(ctx context.Context, tag string) (string, error) {
	if !updater.IsValidTag(tag) {
		return "", fmt.Errorf("invalid release tag %q", tag)
	}
	if u.ProjectID == "" || u.Region == "" || u.ServiceName == "" {
		return "", errors.New("ProjectID, Region, and ServiceName are required")
	}

	tok, err := u.token(ctx)
	if err != nil {
		return "", fmt.Errorf("acquire GCP access token: %w", err)
	}

	serviceURL := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services/%s",
		strings.TrimRight(u.runAPIBase(), "/"),
		u.ProjectID,
		u.Region,
		u.ServiceName,
	)

	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, serviceURL, nil)
	if err != nil {
		return "", err
	}
	getReq.Header.Set("Authorization", "Bearer "+tok)

	getResp, err := u.httpClient().Do(getReq)
	if err != nil {
		return "", fmt.Errorf("fetch Cloud Run service: %w", err)
	}
	defer getResp.Body.Close()

	if getResp.StatusCode < 200 || getResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(getResp.Body, 4096))
		return "", fmt.Errorf("Cloud Run GET HTTP %d: %s", getResp.StatusCode, strings.TrimSpace(string(body)))
	}

	var svc map[string]any
	if err := json.NewDecoder(getResp.Body).Decode(&svc); err != nil {
		return "", fmt.Errorf("decode Cloud Run service JSON: %w", err)
	}

	tmpl, ok := svc["template"].(map[string]any)
	if !ok || tmpl == nil {
		return "", errors.New("Cloud Run service response missing template")
	}
	containers, ok := tmpl["containers"].([]any)
	if !ok || len(containers) == 0 {
		return "", errors.New("Cloud Run service template missing containers")
	}
	c0, ok := containers[0].(map[string]any)
	if !ok || c0 == nil {
		return "", errors.New("Cloud Run service template container[0] is invalid")
	}

	newImage := u.ImageForTag(tag)
	c0["image"] = newImage
	// Clear revision so Cloud Run allocates a fresh revision name.
	delete(tmpl, "revision")

	patchBody := map[string]any{
		"template": tmpl,
	}
	if etag, has := svc["etag"]; has {
		patchBody["etag"] = etag
	}
	encoded, err := json.Marshal(patchBody)
	if err != nil {
		return "", fmt.Errorf("marshal Cloud Run PATCH body: %w", err)
	}

	patchReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, serviceURL+"?updateMask=template", bytes.NewReader(encoded))
	if err != nil {
		return "", err
	}
	patchReq.Header.Set("Authorization", "Bearer "+tok)
	patchReq.Header.Set("Content-Type", "application/json")

	patchResp, err := u.httpClient().Do(patchReq)
	if err != nil {
		return "", fmt.Errorf("patch Cloud Run service: %w", err)
	}
	defer patchResp.Body.Close()

	if patchResp.StatusCode < 200 || patchResp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(patchResp.Body, 4096))
		return "", fmt.Errorf("Cloud Run PATCH HTTP %d: %s", patchResp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(patchResp.Body, 4096))

	u.logger().Info("Triggered Cloud Run service update",
		"service", u.ServiceName,
		"region", u.Region,
		"from_version", u.CurrentVersion,
		"to_version", tag,
		"image", newImage,
	)
	return newImage, nil
}

func (u *Updater) token(ctx context.Context) (string, error) {
	ts := u.TokenSource
	if ts == nil {
		var err error
		ts, err = google.DefaultTokenSource(ctx, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return "", err
		}
	}
	tok, err := ts.Token()
	if err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

func (u *Updater) arRepo() string {
	if s := strings.TrimSpace(u.ARRepo); s != "" {
		return s
	}
	return defaultARRepo
}

func (u *Updater) githubRepo() string {
	if s := strings.TrimSpace(u.GitHubRepo); s != "" {
		return s
	}
	return defaultGitHubRepo
}

func (u *Updater) runAPIBase() string {
	if s := strings.TrimSpace(u.RunAPIBase); s != "" {
		return s
	}
	return defaultRunAPIBase
}

func (u *Updater) githubAPIBase() string {
	if s := strings.TrimSpace(u.GitHubAPIBase); s != "" {
		return s
	}
	return defaultGitHubAPIBase
}

func (u *Updater) httpClient() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (u *Updater) logger() *slog.Logger {
	if u.Logger != nil {
		return u.Logger
	}
	return slog.Default()
}

func (u *Updater) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}
