package installer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
		ProjectID:    " My-Arcade-Proj1 ",
		Region:       "",
		ServiceName:  "",
		AdminEmails:  " Admin@Example.com, admin@example.com , second@example.com ",
		Timezone:     "",
		CustomDomain: "https://PIU.Example.com/",
		AutoUpdate:   true,
	}
	if err := req.NormalizeAndValidate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.ProjectID != "my-arcade-proj1" {
		t.Fatalf("got project_id %q", req.ProjectID)
	}
	if req.Region != "us-central1" {
		t.Fatalf("got region %q", req.Region)
	}
	if req.ServiceName != "piu-yt-uploader" {
		t.Fatalf("got service_name %q", req.ServiceName)
	}
	if req.AdminEmails != "admin@example.com,second@example.com" {
		t.Fatalf("got admin_emails %q", req.AdminEmails)
	}
	if req.CustomDomain != "piu.example.com" {
		t.Fatalf("got custom_domain %q", req.CustomDomain)
	}
	if req.Timezone != "America/New_York" {
		t.Fatalf("got timezone %q", req.Timezone)
	}

	bad := []DeployRequest{
		{ProjectID: "BAD!", AdminEmails: "a@b.com"},
		{ProjectID: "valid-proj-1", AdminEmails: "not-an-email"},
		{ProjectID: "valid-proj-1", AdminEmails: "a@b.com", Region: "invalid"},
		{ProjectID: "valid-proj-1", AdminEmails: "a@b.com", Timezone: "Mars/Olympus"},
		{ProjectID: "valid-proj-1", AdminEmails: "a@b.com", CustomDomain: "localhost"},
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
	hasDomain   bool
	arUpstream  string
	schedURI    string
	schedAuth   string
	revokedTok  string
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
		case path == "/repos/kevinmost/piu-yt-uploader/releases/latest":
			write(200, map[string]any{"tag_name": "v0.3.1"})
		case path == "/oauth/token":
			write(200, map[string]any{"access_token": "fake-access-token", "token_type": "Bearer", "expires_in": 3600})
		case path == "/oauth/userinfo":
			write(200, map[string]any{"email": "club@example.com", "name": "Club Admin"})
		case path == "/oauth/revoke":
			_ = r.ParseForm()
			f.revokedTok = r.FormValue("token")
			write(200, map[string]any{})
		case path == "/v1/projects" && r.Method == http.MethodGet:
			write(200, map[string]any{"projects": []ProjectSummary{{ProjectID: "my-arcade-1", ProjectNumber: "123456", Name: "Arcade"}}})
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
		case path == "/storage/v1/b/my-arcade-1-piu-previews":
			if r.Method == http.MethodGet {
				if f.hasBucket {
					write(200, map[string]any{"name": "my-arcade-1-piu-previews"})
				} else {
					write(404, map[string]any{"error": map[string]any{"message": "not found"}})
				}
			} else {
				write(200, map[string]any{"name": "my-arcade-1-piu-previews"})
			}
		case path == "/storage/v1/b" && r.Method == http.MethodPost:
			f.hasBucket = true
			write(200, map[string]any{"name": "my-arcade-1-piu-previews"})
		case path == "/storage/v1/b/my-arcade-1-piu-previews/iam":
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
			var svc runService
			_ = json.NewDecoder(r.Body).Decode(&svc)
			svc.URI = "https://piu-yt-uploader-xyz.a.run.app"
			f.runService = &svc
			raw, _ := json.Marshal(svc)
			write(200, map[string]any{"name": "operations/run-1", "done": true, "response": json.RawMessage(raw)})
		case strings.HasPrefix(path, "/v2/projects/my-arcade-1/locations/us-central1/services/piu-yt-uploader"):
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
				svc.URI = "https://piu-yt-uploader-xyz.a.run.app"
				f.runService = &svc
				raw, _ := json.Marshal(svc)
				write(200, map[string]any{"name": "operations/run-2", "done": true, "response": json.RawMessage(raw)})
			}
		case path == "/v1/projects/my-arcade-1/locations/us-central1/jobs/piu-yt-uploader-auto-update":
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
		case strings.HasPrefix(path, "/apis/domains.cloudrun.com/v1/namespaces/my-arcade-1/domainmappings"):
			if r.Method == http.MethodGet {
				if f.hasDomain {
					write(200, map[string]any{"metadata": map[string]any{"name": "piu.example.com"}})
				} else {
					write(404, map[string]any{"error": map[string]any{"message": "not found"}})
				}
			} else {
				f.hasDomain = true
				write(200, map[string]any{"metadata": map[string]any{"name": "piu.example.com"}})
			}
		default:
			t.Logf("unhandled mock GCP request: %s %s", r.Method, path)
			write(404, map[string]any{"error": map[string]any{"message": "unhandled: " + path}})
		}
	}))
}

func fakeEndpoints(baseURL string) Endpoints {
	return Endpoints{
		ResourceManager:      baseURL,
		CloudBilling:         baseURL,
		ServiceUsage:         baseURL,
		Firestore:            baseURL,
		ArtifactReg:          baseURL,
		Storage:              baseURL,
		SecretManager:        baseURL,
		IAM:                  baseURL,
		CloudRun:             baseURL,
		CloudScheduler:       baseURL,
		GitHubAPI:            baseURL,
		DomainMappingBaseFmt: baseURL,
	}
}

func TestFullInstallerFlow(t *testing.T) {
	gcp := newFakeGCP()
	ts := gcp.server(t)
	defer ts.Close()

	ep := fakeEndpoints(ts.URL)

	prov := NewProvisioner(ts.Client(), ep)
	prov.pollInterval = 5 * time.Millisecond

	srv, err := NewServer(Config{
		Version:            "v0.3.1",
		PublicBaseURL:      "http://installer.test",
		GoogleClientID:     "inst-cid",
		GoogleClientSecret: "inst-csec",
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

	// 1. Health check
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"oauth_configured":true`) {
		t.Fatalf("unexpected healthz: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Login redirect -> capture state
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/google/login", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 login redirect, got %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "code_challenge_method=S256") {
		t.Fatalf("expected PKCE S256 in login URL: %s", loc)
	}
	statePart := strings.Split(strings.Split(loc, "state=")[1], "&")[0]

	// 3. Callback -> receive session cookie
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=abc&state="+statePart, nil))
	if rec.Code != http.StatusFound || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("expected callback redirect with cookie, got %d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]

	// 4. Projects & billing check
	req := httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "my-arcade-1") {
		t.Fatalf("unexpected /api/projects: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/billing?project_id=my-arcade-1", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"billing_enabled":true`) {
		t.Fatalf("unexpected /api/billing: %d %s", rec.Code, rec.Body.String())
	}

	// 5. SSE Deploy
	body := `{"project_id":"my-arcade-1","admin_emails":"club@example.com","auto_update":true,"custom_domain":"piu.example.com"}`
	req = httptest.NewRequest(http.MethodPost, "/api/deploy", strings.NewReader(body))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	sseBody := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(sseBody, "event: complete") {
		t.Fatalf("unexpected /api/deploy: %d\n%s", rec.Code, sseBody)
	}
	if !strings.Contains(sseBody, "https://piu.example.com/auth/google/callback") {
		t.Fatalf("expected callback URL in complete event:\n%s", sseBody)
	}
	if gcp.arUpstream != "https://ghcr.io" {
		t.Fatalf("expected AR upstream https://ghcr.io, got %q", gcp.arUpstream)
	}
	if gcp.schedURI != "https://piu-yt-uploader-xyz.a.run.app/internal/auto-update" {
		t.Fatalf("unexpected scheduler URI: %q", gcp.schedURI)
	}
	if !strings.HasPrefix(gcp.schedAuth, "Bearer ") || len(gcp.schedAuth) < 20 {
		t.Fatalf("unexpected scheduler auth header: %q", gcp.schedAuth)
	}
	if !gcp.hasDomain {
		t.Fatalf("expected custom domain mapping to be created")
	}

	// 6. Configure OAuth via uploaded client_secret_*.json
	oauthBody := map[string]any{
		"project_id":   "my-arcade-1",
		"region":       "us-central1",
		"service_name": "piu-yt-uploader",
		"public_url":   "https://piu.example.com",
		"oauth_json":   `{"web":{"client_id":"target-cid","client_secret":"target-csec"}}`,
	}
	rawOAuth, _ := json.Marshal(oauthBody)
	req = httptest.NewRequest(http.MethodPost, "/api/oauth", bytes.NewReader(rawOAuth))
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"oauth_ready":true`) {
		t.Fatalf("unexpected /api/oauth: %d %s", rec.Code, rec.Body.String())
	}
	if gcp.secrets[secretGoogleCID] != "target-cid" || gcp.secrets[secretGoogleCSec] != "target-csec" {
		t.Fatalf("expected target OAuth secrets in Secret Manager, got %+v", gcp.secrets)
	}
	var foundCID, foundAdmin bool
	for _, ev := range gcp.runService.Template.Containers[0].Env {
		if ev.Name == "GOOGLE_CLIENT_ID" && ev.ValueSource != nil && ev.ValueSource.SecretKeyRef.Secret == secretGoogleCID {
			foundCID = true
		}
		if ev.Name == "ADMIN_EMAILS" && ev.Value == "club@example.com" {
			foundAdmin = true
		}
	}
	if !foundCID || !foundAdmin {
		t.Fatalf("expected merged Cloud Run env vars (foundCID=%v, foundAdmin=%v)", foundCID, foundAdmin)
	}

	// 7. Logout revokes token & clears session
	req = httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("unexpected /api/logout: %d", rec.Code)
	}
	if gcp.revokedTok != "fake-access-token" {
		t.Fatalf("expected token revoke on logout, got %q", gcp.revokedTok)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rec.Code)
	}
}
