package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestParseOAuthClientJSON(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantID  string
		wantSec string
		wantErr bool
	}{
		{
			name:    "web format",
			input:   `{"web":{"client_id":"cid-web","client_secret":"sec-web"}}`,
			wantID:  "cid-web",
			wantSec: "sec-web",
		},
		{
			name:    "installed format",
			input:   `{"installed":{"client_id":"cid-inst","client_secret":"sec-inst"}}`,
			wantID:  "cid-inst",
			wantSec: "sec-inst",
		},
		{
			name:    "flat format",
			input:   `{"client_id":"cid-flat","client_secret":"sec-flat"}`,
			wantID:  "cid-flat",
			wantSec: "sec-flat",
		},
		{
			name:    "missing secret",
			input:   `{"web":{"client_id":"cid-only"}}`,
			wantErr: true,
		},
		{
			name:    "invalid json",
			input:   `not json`,
			wantErr: true,
		},
		{
			name:    "empty",
			input:   `   `,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, sec, err := ParseOAuthClientJSON([]byte(tc.input))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got id=%q", id)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if id != tc.wantID || sec != tc.wantSec {
				t.Fatalf("got (%q, %q), want (%q, %q)", id, sec, tc.wantID, tc.wantSec)
			}
		})
	}
}

func TestDeployRequestNormalizeAndValidate(t *testing.T) {
	req := DeployRequest{
		Slug:                   "  My-Arcade ",
		ArcadeName:             "  Main Arcade  ",
		ProjectID:              " My-Arcade-Proj1 ",
		Region:                 "",
		ServiceName:            "",
		AdminEmails:            " Admin@Example.com, admin@example.com , second@example.com ",
		Timezone:               "",
		TitlePrefix:            "",
		AutoUpdate:             true,
		AllowedFrontendOrigins: []string{"https://play.example.com/", "https://manage.example.com", "https://play.example.com"},
	}
	if err := req.NormalizeAndValidate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Slug != "my-arcade" {
		t.Fatalf("got slug %q", req.Slug)
	}
	if req.ArcadeName != "Main Arcade" {
		t.Fatalf("got arcade_name %q", req.ArcadeName)
	}
	if req.ProjectID != "my-arcade-proj1" {
		t.Fatalf("got project_id %q", req.ProjectID)
	}
	if req.Region != "us-central1" {
		t.Fatalf("got region %q", req.Region)
	}
	if req.ServiceName != "stream-cab-server" {
		t.Fatalf("got service_name %q", req.ServiceName)
	}
	if req.AdminEmails != "admin@example.com,second@example.com" {
		t.Fatalf("got admin_emails %q", req.AdminEmails)
	}
	if req.Timezone != "America/New_York" {
		t.Fatalf("got timezone %q", req.Timezone)
	}
	if req.TitlePrefix != "Cab Replay" {
		t.Fatalf("got title_prefix %q", req.TitlePrefix)
	}
	if len(req.AllowedFrontendOrigins) != 2 || req.AllowedFrontendOrigins[0] != "https://play.example.com" || req.AllowedFrontendOrigins[1] != "https://manage.example.com" {
		t.Fatalf("got allowed origins %+v", req.AllowedFrontendOrigins)
	}

	bad := []DeployRequest{
		{ProjectID: "BAD!", AdminEmails: "a@b.com"},
		{ProjectID: "valid-proj-1", AdminEmails: "not-an-email"},
		{ProjectID: "valid-proj-1", AdminEmails: "a@b.com", Region: "invalid"},
		{ProjectID: "valid-proj-1", AdminEmails: "a@b.com", Timezone: "Mars/Olympus"},
		{ProjectID: "valid-proj-1", AdminEmails: "a@b.com", Slug: "deploy"},
		{ProjectID: "valid-proj-1", AdminEmails: "a@b.com", ReleaseTag: "v1..2"},
	}
	for i, tc := range bad {
		if err := tc.NormalizeAndValidate(); err == nil {
			t.Errorf("case %d: expected error for %+v", i, tc)
		}
	}
}

func TestSessionStoreLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	store := NewSessionStore()
	store.now = func() time.Time { return now }

	state, verifier, err := store.CreateState()
	if err != nil {
		t.Fatalf("CreateState: %v", err)
	}
	gotVerifier, ok := store.ConsumeState(state)
	if !ok || gotVerifier != verifier {
		t.Fatalf("ConsumeState failed: ok=%v", ok)
	}
	if _, ok := store.ConsumeState(state); ok {
		t.Fatalf("expected state to be single-use")
	}

	sess, err := store.CreateSession("a@example.com", "Alice", "", "tok-123", now.Add(time.Hour))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if !store.BeginDeploy(sess.ID) {
		t.Fatalf("expected BeginDeploy to succeed")
	}
	if store.BeginDeploy(sess.ID) {
		t.Fatalf("expected concurrent BeginDeploy to fail")
	}
	store.EndDeploy(sess.ID, &DeployResult{ProjectID: "my-proj-1"})
	if got, ok := store.Get(sess.ID); !ok || got.LastDeploy == nil || got.LastDeploy.ProjectID != "my-proj-1" {
		t.Fatalf("expected LastDeploy snapshot, got ok=%v last=%+v", ok, got)
	}

	now = now.Add(sessionTTL + time.Minute)
	if _, ok := store.Get(sess.ID); ok {
		t.Fatalf("expected session to expire")
	}
}

type fakeGCP struct {
	mu          sync.Mutex
	secrets     map[string]string
	secretIAM   map[string]iamPolicy
	projectIAM  iamPolicy
	bucketIAM   iamPolicy
	arIAM       iamPolicy
	saIAM       iamPolicy
	runIAM      iamPolicy
	runService  *runService
	hasFS       bool
	hasAR       bool
	hasBucket   bool
	hasSched    bool
	arUpstream  string
	schedURI    string
	schedAuth   string
	revokedTok  string
	deployCalls int
}

func newFakeGCP() *fakeGCP {
	return &fakeGCP{
		secrets:   make(map[string]string),
		secretIAM: make(map[string]iamPolicy),
	}
}

func (f *fakeGCP) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		path := r.URL.Path
		write := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}

		switch {
		case path == "/repos/kevinmost/stream-cab/releases/latest":
			write(200, map[string]any{"tag_name": "v0.4.0"})
		case path == "/oauth/token":
			write(200, map[string]any{"access_token": "fake-access-token", "token_type": "Bearer", "expires_in": 3600})
		case path == "/oauth/userinfo":
			write(200, map[string]any{"email": "club@example.com", "name": "Club Admin"})
		case path == "/oauth/revoke":
			_ = r.ParseForm()
			f.revokedTok = r.FormValue("token")
			write(200, map[string]any{})
		case path == "/v1/projects" && r.Method == http.MethodGet:
			write(200, map[string]any{
				"projects": []map[string]any{
					{"projectId": "my-arcade-1", "projectNumber": "123456", "name": "Arcade"},
				},
			})
		case path == "/v1/projects/my-arcade-1" && r.Method == http.MethodGet:
			write(200, map[string]any{"projectId": "my-arcade-1", "projectNumber": "123456"})
		case path == "/v1/projects/my-arcade-1/billingInfo":
			write(200, map[string]any{"billingEnabled": true})
		case path == "/v1/projects/my-arcade-1:getIamPolicy":
			write(200, f.projectIAM)
		case path == "/v1/projects/my-arcade-1:setIamPolicy":
			var body struct{ Policy iamPolicy }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.projectIAM = body.Policy
			write(200, f.projectIAM)
		case path == "/v1/projects/my-arcade-1/services:batchEnable":
			write(200, map[string]any{"name": "operations/en-1", "done": true})
		case path == "/v1/projects/my-arcade-1/databases/(default)":
			if f.hasFS {
				write(200, map[string]any{"name": "projects/my-arcade-1/databases/(default)"})
			} else {
				write(404, map[string]any{"error": map[string]any{"message": "not found"}})
			}
		case path == "/v1/projects/my-arcade-1/databases" && r.Method == http.MethodPost:
			f.hasFS = true
			write(200, map[string]any{"name": "operations/fs-1", "done": true})
		case strings.HasPrefix(path, "/v1/projects/my-arcade-1/locations/us-central1/repositories/ghcr"):
			if strings.HasSuffix(path, ":getIamPolicy") {
				write(200, f.arIAM)
			} else if strings.HasSuffix(path, ":setIamPolicy") {
				var body struct{ Policy iamPolicy }
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.arIAM = body.Policy
				write(200, f.arIAM)
			} else if f.hasAR {
				write(200, map[string]any{"name": path})
			} else {
				write(404, map[string]any{"error": map[string]any{"message": "not found"}})
			}
		case path == "/v1/projects/my-arcade-1/locations/us-central1/repositories" && r.Method == http.MethodPost:
			var body struct {
				RemoteRepositoryConfig struct {
					DockerRepository struct {
						CustomRepository struct {
							URI string `json:"uri"`
						} `json:"customRepository"`
					} `json:"dockerRepository"`
				} `json:"remoteRepositoryConfig"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.arUpstream = body.RemoteRepositoryConfig.DockerRepository.CustomRepository.URI
			f.hasAR = true
			write(200, map[string]any{"name": "operations/ar-1", "done": true})
		case path == "/storage/v1/b/my-arcade-1-stream-cab-previews":
			if r.Method == http.MethodGet {
				if f.hasBucket {
					write(200, map[string]any{"name": "my-arcade-1-stream-cab-previews"})
				} else {
					write(404, map[string]any{"error": map[string]any{"message": "not found"}})
				}
			} else {
				write(200, map[string]any{"name": "my-arcade-1-stream-cab-previews"})
			}
		case path == "/storage/v1/b" && r.Method == http.MethodPost:
			f.hasBucket = true
			write(200, map[string]any{"name": "my-arcade-1-stream-cab-previews"})
		case path == "/storage/v1/b/my-arcade-1-stream-cab-previews/iam":
			if r.Method == http.MethodGet {
				write(200, f.bucketIAM)
			} else {
				_ = json.NewDecoder(r.Body).Decode(&f.bucketIAM)
				write(200, f.bucketIAM)
			}
		case path == "/v1/projects/my-arcade-1/secrets" && r.Method == http.MethodPost:
			secID := r.URL.Query().Get("secretId")
			f.secrets[secID] = ""
			write(200, map[string]any{"name": secID})
		case strings.HasPrefix(path, "/v1/projects/my-arcade-1/secrets/"):
			rest := strings.TrimPrefix(path, "/v1/projects/my-arcade-1/secrets/")
			switch {
			case strings.HasSuffix(rest, ":addVersion"):
				secID := strings.TrimSuffix(rest, ":addVersion")
				var body struct {
					Payload struct {
						Data string `json:"data"`
					} `json:"payload"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				decoded, _ := base64.StdEncoding.DecodeString(body.Payload.Data)
				f.secrets[secID] = string(decoded)
				write(200, map[string]any{"name": secID + "/versions/1"})
			case strings.HasSuffix(rest, "/versions/latest:access"):
				secID := strings.TrimSuffix(rest, "/versions/latest:access")
				write(200, map[string]any{"payload": map[string]any{"data": base64.StdEncoding.EncodeToString([]byte(f.secrets[secID]))}})
			case strings.HasSuffix(rest, ":getIamPolicy"):
				secID := strings.TrimSuffix(rest, ":getIamPolicy")
				write(200, f.secretIAM[secID])
			case strings.HasSuffix(rest, ":setIamPolicy"):
				secID := strings.TrimSuffix(rest, ":setIamPolicy")
				var body struct{ Policy iamPolicy }
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.secretIAM[secID] = body.Policy
				write(200, body.Policy)
			default:
				if _, ok := f.secrets[rest]; ok {
					write(200, map[string]any{"name": rest})
				} else {
					write(404, map[string]any{"error": map[string]any{"message": "not found"}})
				}
			}
		case strings.HasPrefix(path, "/v1/projects/my-arcade-1/serviceAccounts/"):
			if strings.HasSuffix(path, ":getIamPolicy") {
				write(200, f.saIAM)
			} else {
				var body struct{ Policy iamPolicy }
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.saIAM = body.Policy
				write(200, f.saIAM)
			}
		case path == "/v2/projects/my-arcade-1/locations/us-central1/services" && r.Method == http.MethodPost:
			f.deployCalls++
			var svc runService
			_ = json.NewDecoder(r.Body).Decode(&svc)
			svc.URI = "https://stream-cab-server-xyz.a.run.app"
			f.runService = &svc
			raw, _ := json.Marshal(svc)
			write(200, map[string]any{"name": "operations/run-1", "done": true, "response": json.RawMessage(raw)})
		case strings.HasPrefix(path, "/v2/projects/my-arcade-1/locations/us-central1/services/stream-cab-server"):
			switch {
			case strings.HasSuffix(path, ":getIamPolicy"):
				write(200, f.runIAM)
			case strings.HasSuffix(path, ":setIamPolicy"):
				var body struct{ Policy iamPolicy }
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.runIAM = body.Policy
				write(200, f.runIAM)
			case r.Method == http.MethodGet:
				if f.runService == nil {
					write(404, map[string]any{"error": map[string]any{"message": "not found"}})
				} else {
					write(200, f.runService)
				}
			case r.Method == http.MethodPatch:
				var svc runService
				_ = json.NewDecoder(r.Body).Decode(&svc)
				svc.URI = "https://stream-cab-server-xyz.a.run.app"
				f.runService = &svc
				raw, _ := json.Marshal(svc)
				write(200, map[string]any{"name": "operations/run-2", "done": true, "response": json.RawMessage(raw)})
			}
		case path == "/v1/projects/my-arcade-1/locations/us-central1/jobs/stream-cab-server-auto-update":
			if r.Method == http.MethodGet {
				if f.hasSched {
					write(200, map[string]any{"name": path})
				} else {
					write(404, map[string]any{"error": map[string]any{"message": "not found"}})
				}
			} else {
				var body struct {
					HTTPTarget struct {
						URI     string            `json:"uri"`
						Headers map[string]string `json:"headers"`
					} `json:"httpTarget"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				f.schedURI = body.HTTPTarget.URI
				f.schedAuth = body.HTTPTarget.Headers["Authorization"]
				write(200, map[string]any{"name": path})
			}
		case path == "/v1/projects/my-arcade-1/locations/us-central1/jobs" && r.Method == http.MethodPost:
			var body struct {
				HTTPTarget struct {
					URI     string            `json:"uri"`
					Headers map[string]string `json:"headers"`
				} `json:"httpTarget"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.schedURI = body.HTTPTarget.URI
			f.schedAuth = body.HTTPTarget.Headers["Authorization"]
			f.hasSched = true
			write(200, map[string]any{"name": "job"})
		default:
			t.Logf("unhandled mock GCP request: %s %s", r.Method, path)
			write(404, map[string]any{"error": map[string]any{"message": "unhandled: " + path}})
		}
	}))
}

func fakeEndpoints(baseURL string) Endpoints {
	return Endpoints{
		ResourceManager: baseURL,
		CloudBilling:    baseURL,
		ServiceUsage:    baseURL,
		Firestore:       baseURL,
		ArtifactReg:     baseURL,
		Storage:         baseURL,
		SecretManager:   baseURL,
		IAM:             baseURL,
		CloudRun:        baseURL,
		CloudScheduler:  baseURL,
		GitHubAPI:       baseURL,
	}
}

func newTestServer(t *testing.T, ts *httptest.Server, baseURL string, dir DirectoryStore, hubAdmins []string) *Server {
	t.Helper()
	prov := NewProvisioner(ts.Client(), fakeEndpoints(ts.URL))
	prov.pollInterval = 5 * time.Millisecond
	prov.apiPropagationWait = 250 * time.Millisecond
	srv, err := NewServer(Config{
		Version:            "v0.4.0",
		BaseURL:            baseURL,
		HubAdminEmails:     hubAdmins,
		Directory:          dir,
		GoogleClientID:     "hub-cid",
		GoogleClientSecret: "hub-csec",
		Provisioner:        prov,
		OAuthEndpoint: oauth2.Endpoint{
			AuthURL:  ts.URL + "/oauth/auth",
			TokenURL: ts.URL + "/oauth/token",
		},
		UserInfoURL: ts.URL + "/oauth/userinfo",
		RevokeURL:   ts.URL + "/oauth/revoke",
		HTTPClient:  ts.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv
}

func doLogin(t *testing.T, srv *Server, baseURL string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/auth/google/login", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 login redirect, got %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "code_challenge_method=S256") {
		t.Fatalf("expected PKCE S256 in login URL: %s", loc)
	}
	if !strings.Contains(loc, url.QueryEscape(baseURL+"/admin/deploy/auth/google/callback")) {
		t.Fatalf("expected /admin/deploy/auth/google/callback redirect_uri in login URL: %s", loc)
	}
	statePart := strings.Split(strings.Split(loc, "state=")[1], "&")[0]

	cbReq := httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/auth/google/callback?code=abc&state="+statePart, nil)
	cbRec := httptest.NewRecorder()
	srv.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("expected callback redirect, got %d", cbRec.Code)
	}
	if cbRec.Header().Get("Location") != "/admin/deploy" {
		t.Fatalf("expected callback redirect to /admin/deploy, got %q", cbRec.Header().Get("Location"))
	}
	cookies := cbRec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != sessionCookieName {
		t.Fatalf("expected cookie %q, got %+v", sessionCookieName, cookies)
	}
	c := cookies[0]
	if c.Path != deployCookiePath {
		t.Fatalf("expected session cookie Path=%q, got %q", deployCookiePath, c.Path)
	}
	if !c.HttpOnly {
		t.Fatalf("expected session cookie HttpOnly=true")
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected session cookie SameSite=Lax, got %v", c.SameSite)
	}
	return c
}

func TestFullHubDeployFlow(t *testing.T) {
	gcp := newFakeGCP()
	ts := gcp.server(t)
	defer ts.Close()

	dir := NewMemoryDirectoryStore()
	// Pre-claim a slug owned by someone else to test pre-deploy 409 conflict.
	if _, err := dir.Upsert(context.Background(), ArcadeEntry{
		Slug:        "taken-slug",
		Name:        "Other Arcade",
		APIURL:      "https://other.a.run.app",
		OwnerEmails: []string{"other@example.com"},
	}, "other@example.com", false); err != nil {
		t.Fatalf("seed dir: %v", err)
	}

	const baseURL = "https://hub.example.test"
	srv := newTestServer(t, ts, baseURL, dir, nil)

	// 1. Health check.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/healthz", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"oauth_configured":true`) {
		t.Fatalf("unexpected healthz: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Authenticate under /admin/deploy (cookie scoped to Path=/admin/deploy).
	cookie := doLogin(t, srv, baseURL)

	// 3. Projects & billing check.
	req := httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/api/projects", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"project_id":"my-arcade-1"`) || !strings.Contains(rec.Body.String(), `"project_number":"123456"`) {
		t.Fatalf("unexpected /admin/deploy/api/projects: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/api/billing?project_id=my-arcade-1", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"billing_enabled":true`) {
		t.Fatalf("unexpected /admin/deploy/api/billing: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Attempting to deploy over another owner's slug fails with 409 BEFORE provisioning.
	conflictBody := `{"slug":"taken-slug","arcade_name":"Mine","project_id":"my-arcade-1","admin_emails":"club@example.com"}`
	req = httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/deploy", strings.NewReader(conflictBody))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on slug conflict, got %d: %s", rec.Code, rec.Body.String())
	}
	if gcp.deployCalls != 0 {
		t.Fatalf("expected 0 GCP deploy calls on slug conflict, got %d", gcp.deployCalls)
	}

	// 5. SSE Deploy registers slug and configures ALLOWED_FRONTEND_ORIGINS + TITLE_PREFIX.
	body := `{"slug":"club-main","arcade_name":"Club Main","project_id":"my-arcade-1","admin_emails":"club@example.com","title_prefix":"Club Replay","auto_update":true}`
	req = httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/deploy", strings.NewReader(body))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	sseBody := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(sseBody, "event: complete") {
		t.Fatalf("unexpected /admin/deploy/api/deploy: %d\n%s", rec.Code, sseBody)
	}
	if !strings.Contains(sseBody, `"player_url":"https://hub.example.test/club-main"`) ||
		!strings.Contains(sseBody, `"admin_url":"https://hub.example.test/admin/club-main"`) ||
		!strings.Contains(sseBody, `"slug":"club-main"`) ||
		!strings.Contains(sseBody, `"arcade_name":"Club Main"`) {
		t.Fatalf("missing hub URLs in complete event:\n%s", sseBody)
	}
	if gcp.arUpstream != "https://ghcr.io" {
		t.Fatalf("expected AR upstream https://ghcr.io, got %q", gcp.arUpstream)
	}
	if gcp.schedURI != "https://stream-cab-server-xyz.a.run.app/internal/auto-update" {
		t.Fatalf("unexpected scheduler URI: %q", gcp.schedURI)
	}
	if !strings.HasPrefix(gcp.schedAuth, "Bearer ") || len(gcp.schedAuth) < 20 {
		t.Fatalf("unexpected scheduler auth header: %q", gcp.schedAuth)
	}

	var foundOrigins, foundPrefix bool
	for _, ev := range gcp.runService.Template.Containers[0].Env {
		if ev.Name == "ALLOWED_FRONTEND_ORIGINS" && ev.Value == baseURL {
			foundOrigins = true
		}
		if ev.Name == "TITLE_PREFIX" && ev.Value == "Club Replay" {
			foundPrefix = true
		}
	}
	if !foundOrigins || !foundPrefix {
		t.Fatalf("missing ALLOWED_FRONTEND_ORIGINS (%v) or TITLE_PREFIX (%v) in Cloud Run env: %+v", foundOrigins, foundPrefix, gcp.runService.Template.Containers[0].Env)
	}
	res := gcp.runService.Template.Containers[0].Resources
	if !res.CPUIdle {
		t.Fatalf("expected Cloud Run container resources.cpuIdle=true, got false")
	}
	if res.Limits["memory"] != "256Mi" {
		t.Fatalf("expected Cloud Run container memory limit 256Mi, got %q", res.Limits["memory"])
	}

	// Verify entry was persisted in directory.
	entry, err := dir.Get(context.Background(), "club-main")
	if err != nil {
		t.Fatalf("expected club-main in directory: %v", err)
	}
	if entry.APIURL != "https://stream-cab-server-xyz.a.run.app" || !entry.HasOwner("club@example.com") {
		t.Fatalf("unexpected directory entry: %+v", entry)
	}

	// 6. Configure OAuth preserves ALLOWED_FRONTEND_ORIGINS and TITLE_PREFIX.
	oauthBody := map[string]any{
		"project_id":   "my-arcade-1",
		"region":       "us-central1",
		"service_name": "stream-cab-server",
		"public_url":   "https://stream-cab-server-xyz.a.run.app",
		"oauth_json":   `{"web":{"client_id":"target-cid","client_secret":"target-csec"}}`,
	}
	rawOAuth, _ := json.Marshal(oauthBody)
	req = httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/oauth", bytes.NewReader(rawOAuth))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"oauth_ready":true`) {
		t.Fatalf("unexpected /admin/deploy/api/oauth: %d %s", rec.Code, rec.Body.String())
	}
	if gcp.secrets[secretGoogleCID] != "target-cid" || gcp.secrets[secretGoogleCSec] != "target-csec" {
		t.Fatalf("expected target OAuth secrets in Secret Manager, got %+v", gcp.secrets)
	}
	var foundCID, foundAdmin, preservedOrigins, preservedPrefix bool
	for _, ev := range gcp.runService.Template.Containers[0].Env {
		switch ev.Name {
		case "GOOGLE_CLIENT_ID":
			foundCID = ev.ValueSource != nil && ev.ValueSource.SecretKeyRef.Secret == secretGoogleCID
		case "ADMIN_EMAILS":
			foundAdmin = ev.Value == "club@example.com"
		case "ALLOWED_FRONTEND_ORIGINS":
			preservedOrigins = ev.Value == baseURL
		case "TITLE_PREFIX":
			preservedPrefix = ev.Value == "Club Replay"
		}
	}
	if !foundCID || !foundAdmin || !preservedOrigins || !preservedPrefix {
		t.Fatalf("expected merged env vars (cid=%v admin=%v origins=%v prefix=%v)", foundCID, foundAdmin, preservedOrigins, preservedPrefix)
	}

	// 7. Logout revokes token & clears cookie with Path=/admin/deploy.
	req = httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/logout", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("unexpected /admin/deploy/api/logout: %d", rec.Code)
	}
	cleared := rec.Result().Cookies()
	if len(cleared) == 0 || cleared[0].Name != sessionCookieName || cleared[0].Path != deployCookiePath || cleared[0].MaxAge >= 0 {
		t.Fatalf("expected cleared cookie with Path=%q MaxAge<0, got %+v", deployCookiePath, cleared)
	}
	if gcp.revokedTok != "fake-access-token" {
		t.Fatalf("expected token revoke on logout, got %q", gcp.revokedTok)
	}
	req = httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/api/projects", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rec.Code)
	}
}

func TestSingleHostRoutingAndPrivacy(t *testing.T) {
	gcp := newFakeGCP()
	ts := gcp.server(t)
	defer ts.Close()

	dir := NewMemoryDirectoryStore()
	if _, err := dir.Upsert(context.Background(), ArcadeEntry{
		Slug:        "neon-room",
		Name:        `Neon "Room" <1> & Co`,
		APIURL:      "https://neon-backend.a.run.app",
		OwnerEmails: []string{"secret-owner@example.com"},
		ProjectID:   "secret-gcp-proj",
		Region:      "us-west1",
		ServiceName: "stream-cab-server",
	}, "secret-owner@example.com", false); err != nil {
		t.Fatalf("seed dir: %v", err)
	}

	const baseURL = "https://hub.example.test"
	srv := newTestServer(t, ts, baseURL, dir, nil)

	// Player landing page on /.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Find Your Arcade") {
		t.Fatalf("unexpected users landing: %d", rec.Code)
	}
	pageCfgRaw := extractMetaContent(t, rec.Body.String(), "stream-cab-hub-config")
	var pageCfg hubPageConfig
	if err := json.Unmarshal([]byte(pageCfgRaw), &pageCfg); err != nil {
		t.Fatalf("decode hub page config: %v", err)
	}
	if pageCfg.BaseURL != baseURL || pageCfg.Host != "hub.example.test" {
		t.Fatalf("unexpected hub page config: %+v", pageCfg)
	}

	// Legacy /deploy redirects cleanly to /admin/deploy.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/deploy", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/admin/deploy" {
		t.Fatalf("expected /deploy -> 302 /admin/deploy, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Unlisted-only: no list-all endpoint and no top-level /api/projects or /auth/google/login.
	for _, path := range []string{"/api/directory", "/api/directory/check?slug=neon-room", "/api/projects", "/auth/google/login"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s returned %d, want 404", path, rec.Code)
		}
	}

	// Public single-slug lookup returns ONLY PublicArcadeEntry.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/api/directory/neon-room", nil))
	if rec.Code != 200 {
		t.Fatalf("directory get failed: %d %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, secret := range []string{"secret-owner@example.com", "secret-gcp-proj", "owner_emails", "project_id", "us-west1"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("public directory endpoint leaked %q: %s", secret, raw)
		}
	}

	// Player /{slug} injects properly escaped meta tag and dynamic CSP.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/neon-room", nil))
	if rec.Code != 200 {
		t.Fatalf("/{slug} returned %d", rec.Code)
	}
	slugHTML := rec.Body.String()
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "connect-src 'self' https://neon-backend.a.run.app") ||
		!strings.Contains(csp, "img-src 'self' https://neon-backend.a.run.app") ||
		!strings.Contains(csp, "media-src 'self' https://neon-backend.a.run.app") {
		t.Fatalf("unexpected dynamic CSP: %q", csp)
	}
	meta := extractMetaContent(t, slugHTML, "stream-cab-hub")
	var parsed hubArcadeMeta
	if err := json.Unmarshal([]byte(meta), &parsed); err != nil {
		t.Fatalf("failed to decode injected meta JSON %q: %v", meta, err)
	}
	if parsed.Mode != "player" || parsed.APIBase != "https://neon-backend.a.run.app" || parsed.BaseURL != baseURL || parsed.ArcadeName != `Neon "Room" <1> & Co` {
		t.Fatalf("unexpected injected meta: %+v", parsed)
	}

	// Missing slug returns clean 404.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/missing-arcade", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Arcade not found") {
		t.Fatalf("expected 404 HTML for missing slug, got %d", rec.Code)
	}

	// /admin landing page has NO OAuth trigger redirect to cloud-platform scope.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/admin", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Admin Hub") || strings.Contains(rec.Body.String(), "/auth/google/login") {
		t.Fatalf("unexpected /admin home: %d", rec.Code)
	}

	// /admin/deploy serves installer wizard.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Deploy New Arcade") {
		t.Fatalf("unexpected /admin/deploy page: %d", rec.Code)
	}

	// /admin/{slug} injects mode="admin" and dynamic CSP.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/admin/neon-room", nil))
	if rec.Code != 200 {
		t.Fatalf("/admin/{slug} returned %d", rec.Code)
	}
	meta = extractMetaContent(t, rec.Body.String(), "stream-cab-hub")
	if err := json.Unmarshal([]byte(meta), &parsed); err != nil {
		t.Fatalf("decode admin meta: %v", err)
	}
	if parsed.Mode != "admin" {
		t.Fatalf("expected mode=admin, got %q", parsed.Mode)
	}

	// /admin/deploy/api/directory/check never leaks owner emails or backend URL.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/api/directory/check?slug=neon-room", nil))
	if rec.Code != 200 {
		t.Fatalf("directory check returned %d", rec.Code)
	}
	checkBody := rec.Body.String()
	if !strings.Contains(checkBody, `"available":false`) || !strings.Contains(checkBody, `"owned_by_you":false`) {
		t.Fatalf("unexpected check response: %s", checkBody)
	}
	if strings.Contains(checkBody, "secret-owner@example.com") || strings.Contains(checkBody, "neon-backend.a.run.app") {
		t.Fatalf("directory check leaked metadata: %s", checkBody)
	}

	// /admin/deploy/api/directory/check returns available=true for free slug and error for reserved.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/api/directory/check?slug=brand-new", nil))
	if !strings.Contains(rec.Body.String(), `"available":true`) {
		t.Fatalf("expected available=true, got %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/admin/deploy/api/directory/check?slug=deploy", nil))
	if !strings.Contains(rec.Body.String(), `"available":false`) || !strings.Contains(rec.Body.String(), "reserved") {
		t.Fatalf("expected reserved error, got %s", rec.Body.String())
	}

	// Static assets from webui.FS() (including hashed Vite assets) are served cleanly.
	assetPaths := regexp.MustCompile(`/static/assets/[^"' >]+`).FindAllString(slugHTML, -1)
	if len(assetPaths) == 0 {
		t.Fatalf("expected at least one /static/assets/ path in /{slug} HTML")
	}
	for _, p := range []string{"/static/notfound.css", "/privacy", "/terms", "/favicon.svg"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+p, nil))
		if rec.Code != 200 {
			t.Errorf("%s returned %d, want 200", p, rec.Code)
		}
	}
	for _, p := range assetPaths {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+p, nil))
		if rec.Code != 200 {
			t.Errorf("%s returned %d, want 200", p, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
			t.Errorf("%s Cache-Control = %q, want immutable", p, cc)
		}
	}
}

func TestDirectoryRegisterHealthzAndDelete(t *testing.T) {
	gcp := newFakeGCP()
	ts := gcp.server(t)
	defer ts.Close()

	healthyBackend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer healthyBackend.Close()

	badJSONBackend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	defer badJSONBackend.Close()

	dir := NewMemoryDirectoryStore()
	const baseURL = "https://hub.example.test"
	srv := newTestServer(t, ts, baseURL, dir, []string{"hubadmin@example.com"})
	srv.healthClient = healthyBackend.Client()

	// Unauthenticated POST /admin/deploy/api/directory returns 401.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/directory", strings.NewReader(`{"slug":"my-cab","name":"My Cab","api_url":"`+healthyBackend.URL+`"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	cookie := doLogin(t, srv, baseURL)

	// Rejects HTTP (non-HTTPS) api_url.
	req := httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/directory", strings.NewReader(`{"slug":"my-cab","name":"My Cab","api_url":"http://insecure.example.com"}`))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for http:// api_url, got %d", rec.Code)
	}

	// Rejects backend whose /healthz returns non-JSON.
	srv.healthClient = badJSONBackend.Client()
	req = httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/directory", strings.NewReader(`{"slug":"my-cab","name":"My Cab","api_url":"`+badJSONBackend.URL+`"}`))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-JSON /healthz, got %d: %s", rec.Code, rec.Body.String())
	}

	// Accepts valid HTTPS backend returning 200 JSON on /healthz.
	srv.healthClient = healthyBackend.Client()
	req = httptest.NewRequest(http.MethodPost, baseURL+"/admin/deploy/api/directory", strings.NewReader(`{"slug":"my-cab","name":"My Cab","api_url":"`+healthyBackend.URL+`"}`))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"player_url":"https://hub.example.test/my-cab"`) || !strings.Contains(rec.Body.String(), `"admin_url":"https://hub.example.test/admin/my-cab"`) {
		t.Fatalf("expected 200 register, got %d: %s", rec.Code, rec.Body.String())
	}

	// Seed a slug owned by someone else -> DELETE returns 403.
	if _, err := dir.Upsert(context.Background(), ArcadeEntry{
		Slug:        "other-cab",
		Name:        "Other Cab",
		APIURL:      healthyBackend.URL,
		OwnerEmails: []string{"other@example.com"},
	}, "other@example.com", false); err != nil {
		t.Fatalf("seed other-cab: %v", err)
	}
	req = httptest.NewRequest(http.MethodDelete, baseURL+"/admin/deploy/api/directory/other-cab", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 deleting other owner's slug, got %d", rec.Code)
	}

	// Owner can delete their own slug.
	req = httptest.NewRequest(http.MethodDelete, baseURL+"/admin/deploy/api/directory/my-cab", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting owned slug, got %d: %s", rec.Code, rec.Body.String())
	}
}

func extractMetaContent(t *testing.T, page, metaName string) string {
	t.Helper()
	needle := `<meta name="` + metaName + `" content="`
	idx := strings.Index(page, needle)
	if idx == -1 {
		t.Fatalf("meta tag %q not found in HTML", metaName)
	}
	rest := page[idx+len(needle):]
	end := strings.Index(rest, `"`)
	if end == -1 {
		t.Fatalf("unterminated meta tag %q", metaName)
	}
	return html.UnescapeString(rest[:end])
}

func TestEnsureFirestoreRetriesAPIPropagation(t *testing.T) {
	t.Run("retries service_disabled until API propagates then creates database", func(t *testing.T) {
		var getCalls, postCalls int
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Method {
			case http.MethodGet:
				getCalls++
				if getCalls <= 2 {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":{"message":"Cloud Firestore API has not been used in project my-proj before or it is disabled."}}`))
					return
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
			case http.MethodPost:
				postCalls++
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"done":true}`))
			default:
				http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			}
		}))
		defer ts.Close()

		ep := DefaultEndpoints()
		ep.Firestore = ts.URL
		prov := NewProvisioner(ts.Client(), ep)
		prov.pollInterval = 5 * time.Millisecond
		prov.apiPropagationWait = 250 * time.Millisecond

		if err := prov.ensureFirestore(context.Background(), "tok", "my-proj", "us-central1"); err != nil {
			t.Fatalf("expected ensureFirestore to succeed after API propagation, got: %v", err)
		}
		if getCalls != 3 || postCalls != 1 {
			t.Fatalf("expected 3 GET calls and 1 POST call, got get=%d post=%d", getCalls, postCalls)
		}
	})

	t.Run("fails immediately on non-propagation 403", func(t *testing.T) {
		var getCalls int
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			getCalls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"Caller does not have permission"}}`))
		}))
		defer ts.Close()

		ep := DefaultEndpoints()
		ep.Firestore = ts.URL
		prov := NewProvisioner(ts.Client(), ep)
		prov.pollInterval = 5 * time.Millisecond
		prov.apiPropagationWait = 250 * time.Millisecond

		if err := prov.ensureFirestore(context.Background(), "tok", "my-proj", "us-central1"); err == nil {
			t.Fatalf("expected ensureFirestore to fail on permission 403")
		}
		if getCalls != 1 {
			t.Fatalf("expected 1 GET call (no retry on non-propagation 403), got %d", getCalls)
		}
	})
}

func TestListProjectsCamelCaseMapping(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"projects": [
				{"projectId": "zebra-123", "projectNumber": "300", "name": "Zebra"},
				{"projectId": "", "projectNumber": "999", "name": "Missing ID"},
				{"projectId": "beta-456", "projectNumber": "200", "name": ""},
				{"projectId": "alpha-789", "projectNumber": "100", "name": "alpha"},
				{"projectId": "alpha-111", "projectNumber": "101", "name": "Alpha"}
			]
		}`))
	}))
	defer ts.Close()

	ep := DefaultEndpoints()
	ep.ResourceManager = ts.URL
	prov := NewProvisioner(ts.Client(), ep)

	got, err := prov.ListProjects(context.Background(), "tok")
	if err != nil {
		t.Fatalf("ListProjects failed: %v", err)
	}
	want := []ProjectSummary{
		{ProjectID: "alpha-111", ProjectNumber: "101", Name: "Alpha"},
		{ProjectID: "alpha-789", ProjectNumber: "100", Name: "alpha"},
		{ProjectID: "beta-456", ProjectNumber: "200", Name: ""},
		{ProjectID: "zebra-123", ProjectNumber: "300", Name: "Zebra"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d projects (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("project[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
