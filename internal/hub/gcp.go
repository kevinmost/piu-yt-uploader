package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// RequiredAPIs lists the Google Cloud APIs enabled on the target project.
// Notice cloudbuild.googleapis.com is intentionally omitted because the
// installer deploys prebuilt container images mirrored from GHCR.
var RequiredAPIs = []string{
	"run.googleapis.com",
	"artifactregistry.googleapis.com",
	"cloudscheduler.googleapis.com",
	"firestore.googleapis.com",
	"storage.googleapis.com",
	"secretmanager.googleapis.com",
	"youtube.googleapis.com",
	"iam.googleapis.com",
}

const (
	defaultServiceName = "stream-cab-server"
	defaultARRepo      = "ghcr"
	defaultRegion      = "us-central1"
	defaultTimezone    = "America/New_York"
	defaultGitHubRepo  = "kevinmost/stream-cab"
	defaultTitlePrefix = "Cab Replay"

	secretEncryptionKey = "stream-cab-encryption-key"
	secretAutoUpdate    = "stream-cab-auto-update-secret"
	secretGoogleCID     = "stream-cab-google-client-id"
	secretGoogleCSec    = "stream-cab-google-client-secret"
)

var (
	validProjectID   = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	validRegion      = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	validServiceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,48}[a-z0-9]$`)
	validTag         = regexp.MustCompile(`^v[0-9A-Za-z._-]+$`)
)

// Endpoints allows overriding upstream API base URLs in unit tests.
type Endpoints struct {
	ResourceManager string
	CloudBilling    string
	ServiceUsage    string
	Firestore       string
	ArtifactReg     string
	Storage         string
	SecretManager   string
	IAM             string
	CloudRun        string
	CloudScheduler  string
	GitHubAPI       string
}

// DefaultEndpoints returns Google Cloud's production REST API base URLs.
func DefaultEndpoints() Endpoints {
	return Endpoints{
		ResourceManager: "https://cloudresourcemanager.googleapis.com",
		CloudBilling:    "https://cloudbilling.googleapis.com",
		ServiceUsage:    "https://serviceusage.googleapis.com",
		Firestore:       "https://firestore.googleapis.com",
		ArtifactReg:     "https://artifactregistry.googleapis.com",
		Storage:         "https://storage.googleapis.com",
		SecretManager:   "https://secretmanager.googleapis.com",
		IAM:             "https://iam.googleapis.com",
		CloudRun:        "https://run.googleapis.com",
		CloudScheduler:  "https://cloudscheduler.googleapis.com",
		GitHubAPI:       "https://api.github.com",
	}
}

// ProjectSummary represents a selectable GCP project.
type ProjectSummary struct {
	ProjectID     string `json:"project_id"`
	ProjectNumber string `json:"project_number"`
	Name          string `json:"name"`
}

// BillingStatus reports whether billing is enabled on a project.
type BillingStatus struct {
	ProjectID      string `json:"project_id"`
	BillingEnabled *bool  `json:"billing_enabled"` // nil if unable to check
	Message        string `json:"message,omitempty"`
}

// DeployRequest holds the validated user configuration for provisioning.
type DeployRequest struct {
	Slug                   string   `json:"slug"`
	ArcadeName             string   `json:"arcade_name"`
	ProjectID              string   `json:"project_id"`
	Region                 string   `json:"region"`
	ServiceName            string   `json:"service_name"`
	AdminEmails            string   `json:"admin_emails"`
	Timezone               string   `json:"timezone"`
	TitlePrefix            string   `json:"title_prefix"`
	AutoUpdate             bool     `json:"auto_update"`
	ReleaseTag             string   `json:"release_tag"`
	AllowedFrontendOrigins []string `json:"-"`
	GitHubRepo             string   `json:"-"`
}

// ProgressEvent is emitted as each provisioning step progresses.
type ProgressEvent struct {
	Step    string `json:"step"`
	Status  string `json:"status"` // running, done, warning, error
	Message string `json:"message"`
}

// DeployResult summarizes a completed provisioning run.
type DeployResult struct {
	Slug           string `json:"slug,omitempty"`
	ArcadeName     string `json:"arcade_name,omitempty"`
	PlayerURL      string `json:"player_url,omitempty"`
	AdminURL       string `json:"admin_url,omitempty"`
	ProjectID      string `json:"project_id"`
	ProjectNumber  string `json:"project_number"`
	Region         string `json:"region"`
	ServiceName    string `json:"service_name"`
	ServiceURL     string `json:"service_url"`
	PublicURL      string `json:"public_url"`
	ReleaseTag     string `json:"release_tag"`
	AutoUpdate     bool   `json:"auto_update"`
	SchedulerJob   string `json:"scheduler_job"`
	OAuthReady     bool   `json:"oauth_ready"`
	CallbackURL    string `json:"callback_url"`
	ConsentURL     string `json:"consent_url"`
	ScopesURL      string `json:"scopes_url,omitempty"`
	AudienceURL    string `json:"audience_url,omitempty"`
	CreateOAuthURL string `json:"create_oauth_url"`
}

// NormalizeAndValidate cleans and validates a DeployRequest.
func (r *DeployRequest) NormalizeAndValidate() error {
	if strings.TrimSpace(r.Slug) != "" {
		slug, err := ValidateSlug(r.Slug)
		if err != nil {
			return err
		}
		r.Slug = slug
	}
	r.ArcadeName = strings.TrimSpace(r.ArcadeName)
	if len(r.ArcadeName) > 80 {
		return errors.New("arcade name must be 80 characters or fewer")
	}
	r.ProjectID = strings.ToLower(strings.TrimSpace(r.ProjectID))
	if !validProjectID.MatchString(r.ProjectID) {
		return errors.New("invalid GCP project ID (expected 6-30 lowercase letters, digits, or hyphens)")
	}
	r.Region = strings.ToLower(strings.TrimSpace(r.Region))
	if r.Region == "" {
		r.Region = defaultRegion
	}
	if !validRegion.MatchString(r.Region) {
		return fmt.Errorf("invalid GCP region %q (e.g. us-central1)", r.Region)
	}
	r.ServiceName = strings.ToLower(strings.TrimSpace(r.ServiceName))
	if r.ServiceName == "" {
		r.ServiceName = defaultServiceName
	}
	if !validServiceName.MatchString(r.ServiceName) {
		return fmt.Errorf("invalid Cloud Run service name %q", r.ServiceName)
	}
	r.Timezone = strings.TrimSpace(r.Timezone)
	if r.Timezone == "" {
		r.Timezone = defaultTimezone
	}
	if _, err := time.LoadLocation(r.Timezone); err != nil {
		return fmt.Errorf("invalid timezone %q (use an IANA zone like America/New_York)", r.Timezone)
	}
	r.TitlePrefix = strings.TrimSpace(r.TitlePrefix)
	if r.TitlePrefix == "" {
		r.TitlePrefix = defaultTitlePrefix
	}
	if len(r.TitlePrefix) > 60 {
		return errors.New("replay title prefix must be 60 characters or fewer")
	}
	admins := normalizeEmailList(r.AdminEmails)
	if len(admins) == 0 {
		return errors.New("at least one admin Google email is required")
	}
	r.AdminEmails = strings.Join(admins, ",")

	r.AllowedFrontendOrigins = dedupeOrigins(r.AllowedFrontendOrigins)

	r.ReleaseTag = strings.TrimSpace(r.ReleaseTag)
	if r.ReleaseTag != "" && (!validTag.MatchString(r.ReleaseTag) || strings.Contains(r.ReleaseTag, "..")) {
		return fmt.Errorf("invalid release tag %q", r.ReleaseTag)
	}
	if strings.TrimSpace(r.GitHubRepo) == "" {
		r.GitHubRepo = defaultGitHubRepo
	}
	return nil
}

func dedupeOrigins(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		o, err := URLOrigin(item)
		if err != nil || seen[o] {
			continue
		}
		seen[o] = true
		out = append(out, o)
	}
	return out
}

func normalizeEmailList(raw string) []string {
	parts := strings.Split(raw, ",")
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		email := strings.ToLower(strings.TrimSpace(p))
		if email == "" || !strings.Contains(email, "@") || seen[email] {
			continue
		}
		seen[email] = true
		out = append(out, email)
	}
	return out
}

// Provisioner executes GCP REST API calls on behalf of a signed-in user token.
type Provisioner struct {
	httpClient         *http.Client
	endpoints          Endpoints
	pollInterval       time.Duration
	maxWait            time.Duration
	apiPropagationWait time.Duration
}

// NewProvisioner constructs a Provisioner with production endpoints.
func NewProvisioner(client *http.Client, endpoints Endpoints) *Provisioner {
	if client == nil {
		client = &http.Client{Timeout: 45 * time.Second}
	}
	if endpoints.ResourceManager == "" {
		endpoints = DefaultEndpoints()
	}
	return &Provisioner{
		httpClient:         client,
		endpoints:          endpoints,
		pollInterval:       2 * time.Second,
		maxWait:            4 * time.Minute,
		apiPropagationWait: 45 * time.Second,
	}
}

type apiError struct {
	StatusCode int
	Body       string
	Message    string
}

func (e *apiError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Body)
}

func parseAPIError(status int, raw []byte) *apiError {
	var wrapper struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &wrapper)
	body := strings.TrimSpace(string(raw))
	if len(body) > 500 {
		body = body[:500] + "..."
	}
	return &apiError{
		StatusCode: status,
		Body:       body,
		Message:    wrapper.Error.Message,
	}
}

func (p *Provisioner) doJSON(ctx context.Context, token, method, rawURL string, reqBody, out any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return 0, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, parseAPIError(resp.StatusCode, raw)
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode response from %s: %w", rawURL, err)
		}
	}
	return resp.StatusCode, nil
}

func isAPIPropagationError(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusForbidden {
		return false
	}
	msg := strings.ToLower(ae.Message + " " + ae.Body)
	return strings.Contains(msg, "service_disabled") ||
		strings.Contains(msg, "has not been used in project") ||
		strings.Contains(msg, "it is disabled") ||
		strings.Contains(msg, "api is not enabled") ||
		strings.Contains(msg, "not enabled")
}

func (p *Provisioner) waitInterval() time.Duration {
	if p.pollInterval > 0 {
		return p.pollInterval
	}
	return 2 * time.Second
}

func (p *Provisioner) propagationBudget() time.Duration {
	if p.apiPropagationWait > 0 {
		return p.apiPropagationWait
	}
	return 45 * time.Second
}

// doWaitAPI retries newly enabled API propagation 403s (up to apiPropagationWait)
// and transient 429/502/503/504 responses, while returning 404/409 immediately.
func (p *Provisioner) doWaitAPI(ctx context.Context, token, method, rawURL string, reqBody, out any) (int, error) {
	propDeadline := time.Now().Add(p.propagationBudget())
	transientWait := 750 * time.Millisecond
	transientAttempts := 0
	for {
		status, err := p.doJSON(ctx, token, method, rawURL, reqBody, out)
		if err == nil {
			return status, nil
		}
		if isAPIPropagationError(err) && time.Now().Before(propDeadline) {
			select {
			case <-ctx.Done():
				return status, ctx.Err()
			case <-time.After(p.waitInterval()):
			}
			continue
		}
		if (status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable || status == http.StatusBadGateway || status == http.StatusGatewayTimeout) && transientAttempts < 3 {
			transientAttempts++
			select {
			case <-ctx.Done():
				return status, ctx.Err()
			case <-time.After(transientWait):
				transientWait *= 2
			}
			continue
		}
		return status, err
	}
}

func (p *Provisioner) doRetry(ctx context.Context, token, method, rawURL string, reqBody, out any) (int, error) {
	propDeadline := time.Now().Add(p.propagationBudget())
	wait := 750 * time.Millisecond
	attempts := 0
	for {
		status, err := p.doJSON(ctx, token, method, rawURL, reqBody, out)
		if err == nil {
			return status, nil
		}
		if isAPIPropagationError(err) && time.Now().Before(propDeadline) {
			select {
			case <-ctx.Done():
				return status, ctx.Err()
			case <-time.After(p.waitInterval()):
			}
			continue
		}
		if attempts >= 3 || (status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable && status != http.StatusBadGateway && status != http.StatusGatewayTimeout && status != http.StatusConflict) {
			return status, err
		}
		attempts++
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-time.After(wait):
			wait *= 2
		}
	}
}

// ListProjects returns active GCP projects accessible to the user token.
func (p *Provisioner) ListProjects(ctx context.Context, token string) ([]ProjectSummary, error) {
	var projects []ProjectSummary
	pageToken := ""
	for {
		u := fmt.Sprintf("%s/v1/projects?filter=%s&pageSize=200",
			p.endpoints.ResourceManager, url.QueryEscape("lifecycleState:ACTIVE"))
		if pageToken != "" {
			u += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			Projects []struct {
				ProjectID     string `json:"projectId"`
				ProjectNumber string `json:"projectNumber"`
				Name          string `json:"name"`
			} `json:"projects"`
			NextPageToken string `json:"nextPageToken"`
		}
		if _, err := p.doJSON(ctx, token, http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Projects {
			if item.ProjectID == "" {
				continue
			}
			projects = append(projects, ProjectSummary{
				ProjectID:     item.ProjectID,
				ProjectNumber: item.ProjectNumber,
				Name:          item.Name,
			})
		}
		if resp.NextPageToken == "" || len(projects) >= 500 {
			break
		}
		pageToken = resp.NextPageToken
	}
	sort.Slice(projects, func(i, j int) bool {
		ni := strings.ToLower(projects[i].Name)
		if ni == "" {
			ni = strings.ToLower(projects[i].ProjectID)
		}
		nj := strings.ToLower(projects[j].Name)
		if nj == "" {
			nj = strings.ToLower(projects[j].ProjectID)
		}
		if ni != nj {
			return ni < nj
		}
		return projects[i].ProjectID < projects[j].ProjectID
	})
	return projects, nil
}

// CheckBilling inspects whether billing is enabled on the target project.
func (p *Provisioner) CheckBilling(ctx context.Context, token, projectID string) BillingStatus {
	projectID = strings.ToLower(strings.TrimSpace(projectID))
	status := BillingStatus{ProjectID: projectID}
	if !validProjectID.MatchString(projectID) {
		status.Message = "Invalid project ID."
		return status
	}
	u := fmt.Sprintf("%s/v1/projects/%s/billingInfo", p.endpoints.CloudBilling, url.PathEscape(projectID))
	var resp struct {
		BillingEnabled bool `json:"billingEnabled"`
	}
	_, err := p.doJSON(ctx, token, http.MethodGet, u, nil, &resp)
	if err != nil {
		status.Message = "Could not verify billing status (Cloud Billing API may be disabled on this project). You can still proceed if billing is linked."
		return status
	}
	enabled := resp.BillingEnabled
	status.BillingEnabled = &enabled
	if !enabled {
		status.Message = "Billing is not enabled on this project. Link a billing account before deploying."
	}
	return status
}

// ResolveLatestTag queries GitHub Releases for the latest release tag.
func (p *Provisioner) ResolveLatestTag(ctx context.Context, githubRepo string) (string, error) {
	if githubRepo == "" {
		githubRepo = defaultGitHubRepo
	}
	u := fmt.Sprintf("%s/repos/%s/releases/latest", p.endpoints.GitHubAPI, githubRepo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "stream-cab-hub")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GitHub releases API returned HTTP %d", resp.StatusCode)
	}
	var body struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if !validTag.MatchString(body.TagName) || strings.Contains(body.TagName, "..") {
		return "", fmt.Errorf("unexpected release tag %q", body.TagName)
	}
	return body.TagName, nil
}

type operation struct {
	Name  string `json:"name"`
	Done  bool   `json:"done"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
}

func (p *Provisioner) waitOperation(ctx context.Context, token, baseURL, opName string) (*operation, error) {
	if opName == "" {
		return &operation{Done: true}, nil
	}
	opName = strings.TrimPrefix(opName, "/")
	deadline := time.Now().Add(p.maxWait)
	for {
		var op operation
		u := fmt.Sprintf("%s/%s", strings.TrimRight(baseURL, "/"), opName)
		if _, err := p.doRetry(ctx, token, http.MethodGet, u, nil, &op); err != nil {
			return nil, err
		}
		if op.Done {
			if op.Error != nil {
				return nil, fmt.Errorf("operation %s failed (%d): %s", opName, op.Error.Code, op.Error.Message)
			}
			return &op, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for operation %s", opName)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.pollInterval):
		}
	}
}

func (p *Provisioner) getProjectNumber(ctx context.Context, token, projectID string) (string, error) {
	u := fmt.Sprintf("%s/v1/projects/%s", p.endpoints.ResourceManager, url.PathEscape(projectID))
	var resp struct {
		ProjectNumber string `json:"projectNumber"`
	}
	if _, err := p.doRetry(ctx, token, http.MethodGet, u, nil, &resp); err != nil {
		return "", err
	}
	if resp.ProjectNumber == "" {
		return "", fmt.Errorf("project %s did not return a projectNumber", projectID)
	}
	return resp.ProjectNumber, nil
}

func (p *Provisioner) enableAPIs(ctx context.Context, token, projectID string) error {
	u := fmt.Sprintf("%s/v1/projects/%s/services:batchEnable", p.endpoints.ServiceUsage, url.PathEscape(projectID))
	var op operation
	_, err := p.doRetry(ctx, token, http.MethodPost, u, map[string]any{"serviceIds": RequiredAPIs}, &op)
	if err != nil {
		return err
	}
	if op.Name != "" && !op.Done {
		_, err = p.waitOperation(ctx, token, p.endpoints.ServiceUsage+"/v1", op.Name)
		return err
	}
	return nil
}

func (p *Provisioner) ensureFirestore(ctx context.Context, token, projectID, region string) error {
	getURL := fmt.Sprintf("%s/v1/projects/%s/databases/%s",
		p.endpoints.Firestore, url.PathEscape(projectID), url.PathEscape("(default)"))
	_, err := p.doWaitAPI(ctx, token, http.MethodGet, getURL, nil, nil)
	if err == nil {
		return nil
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusNotFound {
		return err
	}
	createURL := fmt.Sprintf("%s/v1/projects/%s/databases?databaseId=%s",
		p.endpoints.Firestore, url.PathEscape(projectID), url.QueryEscape("(default)"))
	var op operation
	_, err = p.doWaitAPI(ctx, token, http.MethodPost, createURL, map[string]any{
		"type":       "FIRESTORE_NATIVE",
		"locationId": region,
	}, &op)
	if err != nil {
		if errors.As(err, &ae) && ae.StatusCode == http.StatusConflict {
			return nil
		}
		return err
	}
	if op.Name != "" && !op.Done {
		_, err = p.waitOperation(ctx, token, p.endpoints.Firestore+"/v1", op.Name)
		return err
	}
	return nil
}

func (p *Provisioner) ensureArtifactRegistry(ctx context.Context, token, projectID, region, repo string) error {
	getURL := fmt.Sprintf("%s/v1/projects/%s/locations/%s/repositories/%s",
		p.endpoints.ArtifactReg, url.PathEscape(projectID), url.PathEscape(region), url.PathEscape(repo))
	_, err := p.doWaitAPI(ctx, token, http.MethodGet, getURL, nil, nil)
	if err == nil {
		return nil
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusNotFound {
		return err
	}
	createURL := fmt.Sprintf("%s/v1/projects/%s/locations/%s/repositories?repositoryId=%s",
		p.endpoints.ArtifactReg, url.PathEscape(projectID), url.PathEscape(region), url.QueryEscape(repo))
	body := map[string]any{
		"format": "DOCKER",
		"mode":   "REMOTE_REPOSITORY",
		"remoteRepositoryConfig": map[string]any{
			"dockerRepository": map[string]any{
				"customRepository": map[string]any{
					"uri": "https://ghcr.io",
				},
			},
		},
	}
	var op operation
	_, err = p.doWaitAPI(ctx, token, http.MethodPost, createURL, body, &op)
	if err != nil {
		if errors.As(err, &ae) && ae.StatusCode == http.StatusConflict {
			return nil
		}
		return err
	}
	if op.Name != "" && !op.Done {
		_, err = p.waitOperation(ctx, token, p.endpoints.ArtifactReg+"/v1", op.Name)
		return err
	}
	return nil
}

func (p *Provisioner) ensureBucket(ctx context.Context, token, projectID, region, bucket string) error {
	getURL := fmt.Sprintf("%s/storage/v1/b/%s", p.endpoints.Storage, url.PathEscape(bucket))
	lifecycle := map[string]any{
		"rule": []map[string]any{
			{
				"action":    map[string]any{"type": "Delete"},
				"condition": map[string]any{"age": 2},
			},
		},
	}
	_, err := p.doWaitAPI(ctx, token, http.MethodGet, getURL, nil, nil)
	if err == nil {
		_, err = p.doRetry(ctx, token, http.MethodPatch, getURL, map[string]any{
			"lifecycle":        lifecycle,
			"iamConfiguration": map[string]any{"uniformBucketLevelAccess": map[string]any{"enabled": true}},
		}, nil)
		return err
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusNotFound {
		return err
	}
	createURL := fmt.Sprintf("%s/storage/v1/b?project=%s", p.endpoints.Storage, url.QueryEscape(projectID))
	_, err = p.doWaitAPI(ctx, token, http.MethodPost, createURL, map[string]any{
		"name":             bucket,
		"location":         region,
		"iamConfiguration": map[string]any{"uniformBucketLevelAccess": map[string]any{"enabled": true}},
		"lifecycle":        lifecycle,
	}, nil)
	if err != nil && errors.As(err, &ae) && ae.StatusCode == http.StatusConflict {
		return nil
	}
	return err
}

func (p *Provisioner) secretExists(ctx context.Context, token, projectID, name string) (bool, error) {
	u := fmt.Sprintf("%s/v1/projects/%s/secrets/%s",
		p.endpoints.SecretManager, url.PathEscape(projectID), url.PathEscape(name))
	_, err := p.doWaitAPI(ctx, token, http.MethodGet, u, nil, nil)
	if err == nil {
		return true, nil
	}
	var ae *apiError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, err
}

func (p *Provisioner) ensureSecret(ctx context.Context, token, projectID, name string, value string, onlyIfMissing bool) error {
	exists, err := p.secretExists(ctx, token, projectID, name)
	if err != nil {
		return err
	}
	if exists && onlyIfMissing {
		return nil
	}
	if !exists {
		createURL := fmt.Sprintf("%s/v1/projects/%s/secrets?secretId=%s",
			p.endpoints.SecretManager, url.PathEscape(projectID), url.QueryEscape(name))
		_, err = p.doWaitAPI(ctx, token, http.MethodPost, createURL, map[string]any{
			"replication": map[string]any{"automatic": map[string]any{}},
		}, nil)
		if err != nil {
			var ae *apiError
			if !errors.As(err, &ae) || ae.StatusCode != http.StatusConflict {
				return err
			}
		}
	}
	addURL := fmt.Sprintf("%s/v1/projects/%s/secrets/%s:addVersion",
		p.endpoints.SecretManager, url.PathEscape(projectID), url.PathEscape(name))
	_, err = p.doRetry(ctx, token, http.MethodPost, addURL, map[string]any{
		"payload": map[string]any{
			"data": base64.StdEncoding.EncodeToString([]byte(value)),
		},
	}, nil)
	return err
}

func (p *Provisioner) accessSecretLatest(ctx context.Context, token, projectID, name string) (string, error) {
	u := fmt.Sprintf("%s/v1/projects/%s/secrets/%s/versions/latest:access",
		p.endpoints.SecretManager, url.PathEscape(projectID), url.PathEscape(name))
	var resp struct {
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if _, err := p.doRetry(ctx, token, http.MethodGet, u, nil, &resp); err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Payload.Data)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

type iamBinding struct {
	Role    string   `json:"role"`
	Members []string `json:"members"`
}

type iamPolicy struct {
	Version  int          `json:"version,omitempty"`
	Etag     string       `json:"etag,omitempty"`
	Bindings []iamBinding `json:"bindings"`
}

func addIAMBinding(pol *iamPolicy, role, member string) bool {
	if pol.Version == 0 {
		pol.Version = 1
	}
	for i := range pol.Bindings {
		if pol.Bindings[i].Role == role {
			for _, m := range pol.Bindings[i].Members {
				if m == member {
					return false
				}
			}
			pol.Bindings[i].Members = append(pol.Bindings[i].Members, member)
			return true
		}
	}
	pol.Bindings = append(pol.Bindings, iamBinding{Role: role, Members: []string{member}})
	return true
}

func (p *Provisioner) bindIAMWrapped(ctx context.Context, token, getMethod, getURL, setURL, role, member string) error {
	for attempt := 0; attempt < 4; attempt++ {
		var pol iamPolicy
		var getBody any
		if getMethod == http.MethodPost {
			getBody = map[string]any{}
		}
		if _, err := p.doRetry(ctx, token, getMethod, getURL, getBody, &pol); err != nil {
			return err
		}
		if !addIAMBinding(&pol, role, member) {
			return nil
		}
		_, err := p.doWaitAPI(ctx, token, http.MethodPost, setURL, map[string]any{"policy": pol}, nil)
		if err == nil {
			return nil
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusConflict {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("failed to update IAM policy for %s after retries", role)
}

func (p *Provisioner) bindBucketIAM(ctx context.Context, token, bucket, role, member string) error {
	u := fmt.Sprintf("%s/storage/v1/b/%s/iam", p.endpoints.Storage, url.PathEscape(bucket))
	for attempt := 0; attempt < 4; attempt++ {
		var pol iamPolicy
		if _, err := p.doRetry(ctx, token, http.MethodGet, u, nil, &pol); err != nil {
			return err
		}
		if !addIAMBinding(&pol, role, member) {
			return nil
		}
		_, err := p.doWaitAPI(ctx, token, http.MethodPut, u, pol, nil)
		if err == nil {
			return nil
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusPreconditionFailed && ae.StatusCode != http.StatusConflict {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("failed to update bucket IAM policy for %s", bucket)
}

func (p *Provisioner) bindSecretAccessor(ctx context.Context, token, projectID, secretName, runSA string) error {
	base := fmt.Sprintf("%s/v1/projects/%s/secrets/%s",
		p.endpoints.SecretManager, url.PathEscape(projectID), url.PathEscape(secretName))
	return p.bindIAMWrapped(ctx, token, http.MethodGet, base+":getIamPolicy", base+":setIamPolicy",
		"roles/secretmanager.secretAccessor", "serviceAccount:"+runSA)
}

type runEnvVar struct {
	Name        string `json:"name"`
	Value       string `json:"value,omitempty"`
	ValueSource *struct {
		SecretKeyRef struct {
			Secret  string `json:"secret"`
			Version string `json:"version"`
		} `json:"secretKeyRef"`
	} `json:"valueSource,omitempty"`
}

func secretEnv(name, secretName string) runEnvVar {
	ev := runEnvVar{Name: name}
	ev.ValueSource = &struct {
		SecretKeyRef struct {
			Secret  string `json:"secret"`
			Version string `json:"version"`
		} `json:"secretKeyRef"`
	}{}
	ev.ValueSource.SecretKeyRef.Secret = secretName
	ev.ValueSource.SecretKeyRef.Version = "latest"
	return ev
}

type runContainerResources struct {
	Limits  map[string]string `json:"limits"`
	CPUIdle bool              `json:"cpuIdle"`
}

type runContainer struct {
	Image     string                `json:"image"`
	Env       []runEnvVar           `json:"env,omitempty"`
	Resources runContainerResources `json:"resources"`
}

type runService struct {
	Name     string `json:"name,omitempty"`
	URI      string `json:"uri,omitempty"`
	Template struct {
		Scaling struct {
			MinInstanceCount int `json:"minInstanceCount"`
			MaxInstanceCount int `json:"maxInstanceCount"`
		} `json:"scaling"`
		Containers []runContainer `json:"containers"`
	} `json:"template"`
}

func buildRunServiceSpec(imageURI string, envVars []runEnvVar) runService {
	var svc runService
	svc.Template.Scaling.MinInstanceCount = 0
	svc.Template.Scaling.MaxInstanceCount = 3
	// In Cloud Run v2, specifying resources defaults cpuIdle to false (always-allocated CPU),
	// which rejects memory < 512Mi and disables request-based CPU throttling.
	svc.Template.Containers = append(svc.Template.Containers, runContainer{
		Image: imageURI,
		Env:   envVars,
		Resources: runContainerResources{
			Limits: map[string]string{
				"cpu":    "1",
				"memory": "256Mi",
			},
			CPUIdle: true,
		},
	})
	return svc
}

func (p *Provisioner) getRunService(ctx context.Context, token, projectID, region, serviceName string) (*runService, error) {
	u := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services/%s",
		p.endpoints.CloudRun, url.PathEscape(projectID), url.PathEscape(region), url.PathEscape(serviceName))
	var svc runService
	_, err := p.doWaitAPI(ctx, token, http.MethodGet, u, nil, &svc)
	if err != nil {
		return nil, err
	}
	return &svc, nil
}

func (p *Provisioner) upsertRunService(ctx context.Context, token, projectID, region, serviceName, imageURI string, envVars []runEnvVar) (string, error) {
	base := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services",
		p.endpoints.CloudRun, url.PathEscape(projectID), url.PathEscape(region))
	spec := buildRunServiceSpec(imageURI, envVars)

	var exists bool
	if _, err := p.getRunService(ctx, token, projectID, region, serviceName); err == nil {
		exists = true
	} else {
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusNotFound {
			return "", err
		}
	}

	var op operation
	var err error
	if exists {
		patchURL := fmt.Sprintf("%s/%s?updateMask=template.containers,template.scaling", base, url.PathEscape(serviceName))
		_, err = p.doRetry(ctx, token, http.MethodPatch, patchURL, spec, &op)
	} else {
		createURL := fmt.Sprintf("%s?serviceId=%s", base, url.QueryEscape(serviceName))
		_, err = p.doRetry(ctx, token, http.MethodPost, createURL, spec, &op)
	}
	if err != nil {
		return "", err
	}
	if op.Name != "" && !op.Done {
		doneOp, err := p.waitOperation(ctx, token, p.endpoints.CloudRun+"/v2", op.Name)
		if err != nil {
			return "", err
		}
		var outSvc runService
		if len(doneOp.Response) > 0 && json.Unmarshal(doneOp.Response, &outSvc) == nil && outSvc.URI != "" {
			return outSvc.URI, nil
		}
	}
	svc, err := p.getRunService(ctx, token, projectID, region, serviceName)
	if err != nil {
		return "", err
	}
	return svc.URI, nil
}

func (p *Provisioner) ensureRunPublic(ctx context.Context, token, projectID, region, serviceName string) error {
	base := fmt.Sprintf("%s/v2/projects/%s/locations/%s/services/%s",
		p.endpoints.CloudRun, url.PathEscape(projectID), url.PathEscape(region), url.PathEscape(serviceName))
	return p.bindIAMWrapped(ctx, token, http.MethodGet, base+":getIamPolicy", base+":setIamPolicy",
		"roles/run.invoker", "allUsers")
}

func (p *Provisioner) ensureSchedulerJob(ctx context.Context, token, projectID, region, jobName, timezone, serviceURL, autoUpdateSecret string, enabled bool) error {
	parent := fmt.Sprintf("%s/v1/projects/%s/locations/%s/jobs",
		p.endpoints.CloudScheduler, url.PathEscape(projectID), url.PathEscape(region))
	jobPath := fmt.Sprintf("%s/%s", parent, url.PathEscape(jobName))

	var exists bool
	if _, err := p.doWaitAPI(ctx, token, http.MethodGet, jobPath, nil, nil); err == nil {
		exists = true
	} else {
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusNotFound {
			return err
		}
	}

	if !enabled {
		if exists {
			_, err := p.doRetry(ctx, token, http.MethodPost, jobPath+":pause", map[string]any{}, nil)
			return err
		}
		return nil
	}

	body := map[string]any{
		"name":     fmt.Sprintf("projects/%s/locations/%s/jobs/%s", projectID, region, jobName),
		"schedule": "0 4 * * *",
		"timeZone": timezone,
		"httpTarget": map[string]any{
			"uri":        strings.TrimRight(serviceURL, "/") + "/internal/auto-update",
			"httpMethod": "POST",
			"headers": map[string]string{
				"Authorization": "Bearer " + autoUpdateSecret,
			},
		},
	}
	if exists {
		if _, err := p.doRetry(ctx, token, http.MethodPatch, jobPath+"?updateMask=schedule,timeZone,httpTarget", body, nil); err != nil {
			return err
		}
		_, _ = p.doRetry(ctx, token, http.MethodPost, jobPath+":resume", map[string]any{}, nil)
		return nil
	}
	_, err := p.doRetry(ctx, token, http.MethodPost, parent, body, nil)
	return err
}

func buildServerEnv(req DeployRequest, bucket, publicURL string, oauthReady bool) []runEnvVar {
	env := []runEnvVar{
		{Name: "STORE_BACKEND", Value: "firestore"},
		{Name: "GCP_PROJECT_ID", Value: req.ProjectID},
		{Name: "GCP_REGION", Value: req.Region},
		{Name: "GCS_BUCKET", Value: bucket},
		{Name: "GHCR_AR_REPO", Value: defaultARRepo},
		{Name: "GITHUB_REPO", Value: req.GitHubRepo},
		{Name: "ADMIN_EMAILS", Value: req.AdminEmails},
		{Name: "TIMEZONE", Value: req.Timezone},
		secretEnv("ENCRYPTION_KEY_HEX", secretEncryptionKey),
		secretEnv("AUTO_UPDATE_SECRET", secretAutoUpdate),
	}
	if req.TitlePrefix != "" {
		env = append(env, runEnvVar{Name: "TITLE_PREFIX", Value: req.TitlePrefix})
	}
	if len(req.AllowedFrontendOrigins) > 0 {
		env = append(env, runEnvVar{Name: "ALLOWED_FRONTEND_ORIGINS", Value: strings.Join(req.AllowedFrontendOrigins, ",")})
	}
	if publicURL != "" {
		env = append(env, runEnvVar{Name: "PUBLIC_BASE_URL", Value: publicURL})
	}
	if oauthReady {
		env = append(env,
			secretEnv("GOOGLE_CLIENT_ID", secretGoogleCID),
			secretEnv("GOOGLE_CLIENT_SECRET", secretGoogleCSec),
		)
	}
	return env
}

func randomHex32() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Deploy executes the full idempotent Cloud Run provisioning flow and streams progress events.
func (p *Provisioner) Deploy(ctx context.Context, token string, req DeployRequest, emit func(ProgressEvent)) (*DeployResult, error) {
	if err := req.NormalizeAndValidate(); err != nil {
		return nil, err
	}
	if emit == nil {
		emit = func(ProgressEvent) {}
	}
	step := func(id, status, msg string) {
		emit(ProgressEvent{Step: id, Status: status, Message: msg})
	}

	// 1. Resolve release tag
	step("release", "running", "Resolving latest release tag from GitHub…")
	tag := req.ReleaseTag
	if tag == "" {
		resolved, err := p.ResolveLatestTag(ctx, req.GitHubRepo)
		if err != nil {
			step("release", "error", err.Error())
			return nil, fmt.Errorf("resolve latest release tag: %w", err)
		}
		tag = resolved
	}
	step("release", "done", fmt.Sprintf("Using release %s", tag))

	// 2. Enable APIs
	step("apis", "running", "Enabling required Google Cloud APIs…")
	if err := p.enableAPIs(ctx, token, req.ProjectID); err != nil {
		step("apis", "error", err.Error())
		return nil, fmt.Errorf("enable APIs: %w", err)
	}
	step("apis", "done", fmt.Sprintf("Enabled %d APIs", len(RequiredAPIs)))

	// 3. Look up project number (needed for default compute service account)
	projectNum, err := p.getProjectNumber(ctx, token, req.ProjectID)
	if err != nil {
		step("apis", "error", err.Error())
		return nil, fmt.Errorf("describe project %s: %w", req.ProjectID, err)
	}
	runSA := fmt.Sprintf("%s-compute@developer.gserviceaccount.com", projectNum)
	bucket := req.ProjectID + "-stream-cab-previews"

	// 4. Firestore Native database
	step("firestore", "running", fmt.Sprintf("Ensuring Firestore Native database in %s…", req.Region))
	if err := p.ensureFirestore(ctx, token, req.ProjectID, req.Region); err != nil {
		step("firestore", "error", err.Error())
		return nil, fmt.Errorf("ensure Firestore database: %w", err)
	}
	step("firestore", "done", "Firestore Native database ready")

	// 5. Artifact Registry remote mirror for ghcr.io
	step("registry", "running", fmt.Sprintf("Ensuring Artifact Registry GHCR mirror (%s)…", defaultARRepo))
	if err := p.ensureArtifactRegistry(ctx, token, req.ProjectID, req.Region, defaultARRepo); err != nil {
		step("registry", "error", err.Error())
		return nil, fmt.Errorf("ensure Artifact Registry mirror: %w", err)
	}
	step("registry", "done", "Artifact Registry mirror ready")

	// 6. Auto-expiring GCS bucket
	step("storage", "running", fmt.Sprintf("Ensuring Cloud Storage bucket gs://%s (2-day auto-expiry)…", bucket))
	if err := p.ensureBucket(ctx, token, req.ProjectID, req.Region, bucket); err != nil {
		step("storage", "error", err.Error())
		return nil, fmt.Errorf("ensure GCS bucket: %w", err)
	}
	step("storage", "done", fmt.Sprintf("Bucket gs://%s ready", bucket))

	// 7. Internal secrets
	step("secrets", "running", "Generating internal encryption & auto-update secrets…")
	encKey, err := randomHex32()
	if err != nil {
		return nil, err
	}
	updSecret, err := randomHex32()
	if err != nil {
		return nil, err
	}
	if err := p.ensureSecret(ctx, token, req.ProjectID, secretEncryptionKey, encKey, true); err != nil {
		step("secrets", "error", err.Error())
		return nil, fmt.Errorf("ensure %s: %w", secretEncryptionKey, err)
	}
	if err := p.ensureSecret(ctx, token, req.ProjectID, secretAutoUpdate, updSecret, true); err != nil {
		step("secrets", "error", err.Error())
		return nil, fmt.Errorf("ensure %s: %w", secretAutoUpdate, err)
	}
	hasCID, err := p.secretExists(ctx, token, req.ProjectID, secretGoogleCID)
	if err != nil {
		return nil, err
	}
	hasCSec, err := p.secretExists(ctx, token, req.ProjectID, secretGoogleCSec)
	if err != nil {
		return nil, err
	}
	oauthReady := hasCID && hasCSec
	step("secrets", "done", "Secret Manager keys ready")

	// 8. Least-privilege IAM bindings
	step("iam", "running", "Configuring IAM permissions for Cloud Run…")
	for _, sec := range []string{secretEncryptionKey, secretAutoUpdate} {
		if err := p.bindSecretAccessor(ctx, token, req.ProjectID, sec, runSA); err != nil {
			step("iam", "error", err.Error())
			return nil, fmt.Errorf("grant secret accessor on %s: %w", sec, err)
		}
	}
	if oauthReady {
		for _, sec := range []string{secretGoogleCID, secretGoogleCSec} {
			if err := p.bindSecretAccessor(ctx, token, req.ProjectID, sec, runSA); err != nil {
				step("iam", "error", err.Error())
				return nil, fmt.Errorf("grant secret accessor on %s: %w", sec, err)
			}
		}
	}
	projBase := fmt.Sprintf("%s/v1/projects/%s", p.endpoints.ResourceManager, url.PathEscape(req.ProjectID))
	for _, role := range []string{"roles/datastore.user", "roles/run.developer"} {
		if err := p.bindIAMWrapped(ctx, token, http.MethodPost, projBase+":getIamPolicy", projBase+":setIamPolicy", role, "serviceAccount:"+runSA); err != nil {
			step("iam", "error", err.Error())
			return nil, fmt.Errorf("grant %s: %w", role, err)
		}
	}
	if err := p.bindBucketIAM(ctx, token, bucket, "roles/storage.objectAdmin", "serviceAccount:"+runSA); err != nil {
		step("iam", "error", err.Error())
		return nil, fmt.Errorf("grant bucket objectAdmin: %w", err)
	}
	arBase := fmt.Sprintf("%s/v1/projects/%s/locations/%s/repositories/%s",
		p.endpoints.ArtifactReg, url.PathEscape(req.ProjectID), url.PathEscape(req.Region), url.PathEscape(defaultARRepo))
	if err := p.bindIAMWrapped(ctx, token, http.MethodGet, arBase+":getIamPolicy", arBase+":setIamPolicy", "roles/artifactregistry.reader", "serviceAccount:"+runSA); err != nil {
		step("iam", "error", err.Error())
		return nil, fmt.Errorf("grant Artifact Registry reader: %w", err)
	}
	saBase := fmt.Sprintf("%s/v1/projects/%s/serviceAccounts/%s", p.endpoints.IAM, url.PathEscape(req.ProjectID), url.PathEscape(runSA))
	if err := p.bindIAMWrapped(ctx, token, http.MethodPost, saBase+":getIamPolicy", saBase+":setIamPolicy", "roles/iam.serviceAccountUser", "serviceAccount:"+runSA); err != nil {
		step("iam", "error", err.Error())
		return nil, fmt.Errorf("grant serviceAccountUser: %w", err)
	}
	step("iam", "done", "IAM bindings configured")

	// 9. Deploy Cloud Run service
	imageURI := fmt.Sprintf("%s-docker.pkg.dev/%s/%s/%s:%s",
		req.Region, req.ProjectID, defaultARRepo, strings.ToLower(req.GitHubRepo), tag)
	step("cloudrun", "running", fmt.Sprintf("Deploying Cloud Run service %s (%s)…", req.ServiceName, tag))
	serviceURL, err := p.upsertRunService(ctx, token, req.ProjectID, req.Region, req.ServiceName, imageURI, buildServerEnv(req, bucket, "", oauthReady))
	if err != nil {
		step("cloudrun", "error", err.Error())
		return nil, fmt.Errorf("deploy Cloud Run service: %w", err)
	}
	publicURL := serviceURL
	// Wire the now-known *.run.app URL as PUBLIC_BASE_URL.
	if _, err := p.upsertRunService(ctx, token, req.ProjectID, req.Region, req.ServiceName, imageURI, buildServerEnv(req, bucket, publicURL, oauthReady)); err != nil {
		step("cloudrun", "error", err.Error())
		return nil, fmt.Errorf("set PUBLIC_BASE_URL on Cloud Run: %w", err)
	}
	if err := p.ensureRunPublic(ctx, token, req.ProjectID, req.Region, req.ServiceName); err != nil {
		step("cloudrun", "warning", fmt.Sprintf("Service deployed, but could not grant public invoker role: %v", err))
	} else {
		step("cloudrun", "done", fmt.Sprintf("Live at %s", serviceURL))
	}

	// 10. Nightly Cloud Scheduler auto-update job
	schedJob := req.ServiceName + "-auto-update"
	if req.AutoUpdate {
		step("scheduler", "running", fmt.Sprintf("Configuring nightly 4:00 AM auto-update (%s)…", schedJob))
		autoSecretVal, err := p.accessSecretLatest(ctx, token, req.ProjectID, secretAutoUpdate)
		if err != nil {
			step("scheduler", "warning", fmt.Sprintf("Could not read auto-update secret to configure scheduler: %v", err))
		} else if err := p.ensureSchedulerJob(ctx, token, req.ProjectID, req.Region, schedJob, req.Timezone, serviceURL, autoSecretVal, true); err != nil {
			step("scheduler", "warning", fmt.Sprintf("Could not configure Cloud Scheduler: %v", err))
		} else {
			step("scheduler", "done", fmt.Sprintf("Daily 4:00 AM (%s) auto-update enabled", req.Timezone))
		}
	} else {
		step("scheduler", "running", "Ensuring auto-update schedule is paused…")
		_ = p.ensureSchedulerJob(ctx, token, req.ProjectID, req.Region, schedJob, req.Timezone, serviceURL, "", false)
		step("scheduler", "done", "Auto-update disabled")
	}

	result := &DeployResult{
		Slug:           req.Slug,
		ArcadeName:     req.ArcadeName,
		ProjectID:      req.ProjectID,
		ProjectNumber:  projectNum,
		Region:         req.Region,
		ServiceName:    req.ServiceName,
		ServiceURL:     serviceURL,
		PublicURL:      publicURL,
		ReleaseTag:     tag,
		AutoUpdate:     req.AutoUpdate,
		SchedulerJob:   schedJob,
		OAuthReady:     oauthReady,
		CallbackURL:    strings.TrimRight(publicURL, "/") + "/auth/google/callback",
		ConsentURL:     fmt.Sprintf("https://console.cloud.google.com/auth/overview?project=%s", url.QueryEscape(req.ProjectID)),
		ScopesURL:      fmt.Sprintf("https://console.cloud.google.com/auth/scopes?project=%s", url.QueryEscape(req.ProjectID)),
		AudienceURL:    fmt.Sprintf("https://console.cloud.google.com/auth/audience?project=%s", url.QueryEscape(req.ProjectID)),
		CreateOAuthURL: fmt.Sprintf("https://console.cloud.google.com/auth/clients/create?project=%s", url.QueryEscape(req.ProjectID)),
	}
	return result, nil
}

// ConfigureOAuth stores the user's OAuth client credentials in their project's
// Secret Manager and attaches them to the deployed Cloud Run service.
func (p *Provisioner) ConfigureOAuth(ctx context.Context, token, projectID, region, serviceName, clientID, clientSecret, publicURL string) error {
	projectID = strings.ToLower(strings.TrimSpace(projectID))
	region = strings.ToLower(strings.TrimSpace(region))
	serviceName = strings.ToLower(strings.TrimSpace(serviceName))
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	if !validProjectID.MatchString(projectID) || !validRegion.MatchString(region) || !validServiceName.MatchString(serviceName) {
		return errors.New("invalid project, region, or service name")
	}
	if clientID == "" || clientSecret == "" {
		return errors.New("both client_id and client_secret are required")
	}

	projectNum, err := p.getProjectNumber(ctx, token, projectID)
	if err != nil {
		return fmt.Errorf("describe project: %w", err)
	}
	runSA := fmt.Sprintf("%s-compute@developer.gserviceaccount.com", projectNum)

	if err := p.ensureSecret(ctx, token, projectID, secretGoogleCID, clientID, false); err != nil {
		return fmt.Errorf("store %s: %w", secretGoogleCID, err)
	}
	if err := p.ensureSecret(ctx, token, projectID, secretGoogleCSec, clientSecret, false); err != nil {
		return fmt.Errorf("store %s: %w", secretGoogleCSec, err)
	}
	if err := p.bindSecretAccessor(ctx, token, projectID, secretGoogleCID, runSA); err != nil {
		return fmt.Errorf("grant secret accessor on %s: %w", secretGoogleCID, err)
	}
	if err := p.bindSecretAccessor(ctx, token, projectID, secretGoogleCSec, runSA); err != nil {
		return fmt.Errorf("grant secret accessor on %s: %w", secretGoogleCSec, err)
	}

	svc, err := p.getRunService(ctx, token, projectID, region, serviceName)
	if err != nil {
		return fmt.Errorf("get Cloud Run service: %w", err)
	}
	if len(svc.Template.Containers) == 0 {
		return errors.New("Cloud Run service has no container definition")
	}

	// Merge env vars idempotently without losing existing settings.
	envMap := make(map[string]runEnvVar)
	var order []string
	for _, ev := range svc.Template.Containers[0].Env {
		if _, ok := envMap[ev.Name]; !ok {
			order = append(order, ev.Name)
		}
		envMap[ev.Name] = ev
	}
	setEnv := func(ev runEnvVar) {
		if _, ok := envMap[ev.Name]; !ok {
			order = append(order, ev.Name)
		}
		envMap[ev.Name] = ev
	}
	if publicURL != "" {
		setEnv(runEnvVar{Name: "PUBLIC_BASE_URL", Value: strings.TrimRight(publicURL, "/")})
	}
	setEnv(secretEnv("GOOGLE_CLIENT_ID", secretGoogleCID))
	setEnv(secretEnv("GOOGLE_CLIENT_SECRET", secretGoogleCSec))

	merged := make([]runEnvVar, 0, len(order))
	for _, name := range order {
		merged = append(merged, envMap[name])
	}
	imageURI := svc.Template.Containers[0].Image
	_, err = p.upsertRunService(ctx, token, projectID, region, serviceName, imageURI, merged)
	return err
}
