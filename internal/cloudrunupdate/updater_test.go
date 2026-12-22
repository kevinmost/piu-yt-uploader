package cloudrunupdate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestImageForTagLowercasesRepo(t *testing.T) {
	u := &Updater{
		ProjectID:  "my-proj",
		Region:     "us-central1",
		ARRepo:     "ghcr",
		GitHubRepo: "KevinMost/PIU-YT-Uploader",
	}
	got := u.ImageForTag("v0.3.0")
	want := "us-central1-docker.pkg.dev/my-proj/ghcr/kevinmost/piu-yt-uploader:v0.3.0"
	if got != want {
		t.Fatalf("ImageForTag = %q, want %q", got, want)
	}
}

func TestUpdateToTagPreservesTemplateAndDeletesRevision(t *testing.T) {
	var (
		gotMethod string
		gotQuery  string
		gotAuth   string
		gotPatch  map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v2/projects/p1/locations/us-central1/services/piu-yt-uploader" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"etag": "etag-123",
				"template": map[string]any{
					"revision":       "piu-yt-uploader-00042-abc",
					"serviceAccount": "123-compute@developer.gserviceaccount.com",
					"scaling":        map[string]any{"minInstanceCount": 0, "maxInstanceCount": 3},
					"containers": []map[string]any{
						{
							"image": "us-central1-docker.pkg.dev/p1/ghcr/kevinmost/piu-yt-uploader:v0.2.0",
							"env":   []map[string]any{{"name": "STORE_BACKEND", "value": "firestore"}},
						},
					},
				},
			})
		case http.MethodPatch:
			gotMethod = r.Method
			gotQuery = r.URL.RawQuery
			if err := json.NewDecoder(r.Body).Decode(&gotPatch); err != nil {
				t.Errorf("decode PATCH: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"done": false})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	u := &Updater{
		ProjectID:      "p1",
		Region:         "us-central1",
		ServiceName:    "piu-yt-uploader",
		CurrentVersion: "v0.2.0",
		RunAPIBase:     srv.URL,
		TokenSource:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fake-gcp-tok"}),
		HTTPClient:     srv.Client(),
	}

	if _, err := u.UpdateToTag(context.Background(), "dev"); err == nil {
		t.Fatal("expected error for invalid tag 'dev'")
	}

	img, err := u.UpdateToTag(context.Background(), "v0.3.0")
	if err != nil {
		t.Fatalf("UpdateToTag: %v", err)
	}
	wantImg := "us-central1-docker.pkg.dev/p1/ghcr/kevinmost/piu-yt-uploader:v0.3.0"
	if img != wantImg {
		t.Fatalf("returned image = %q, want %q", img, wantImg)
	}
	if gotMethod != http.MethodPatch || gotQuery != "updateMask=template" {
		t.Fatalf("unexpected PATCH request: %s ?%s", gotMethod, gotQuery)
	}
	if gotAuth != "Bearer fake-gcp-tok" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if gotPatch["etag"] != "etag-123" {
		t.Fatalf("etag missing or wrong: %v", gotPatch["etag"])
	}
	tmpl := gotPatch["template"].(map[string]any)
	if _, hasRev := tmpl["revision"]; hasRev {
		t.Fatalf("expected template.revision to be removed, got %v", tmpl["revision"])
	}
	if tmpl["serviceAccount"] != "123-compute@developer.gserviceaccount.com" {
		t.Fatalf("serviceAccount not preserved: %v", tmpl["serviceAccount"])
	}
	c0 := tmpl["containers"].([]any)[0].(map[string]any)
	if c0["image"] != wantImg {
		t.Fatalf("container image = %v, want %q", c0["image"], wantImg)
	}
	env := c0["env"].([]any)
	if len(env) != 1 || env[0].(map[string]any)["name"] != "STORE_BACKEND" {
		t.Fatalf("env vars not preserved: %v", env)
	}
}

func TestCheckLatestCachingAndForce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		tag := "v0.2.0"
		if n >= 2 {
			tag = "v0.3.0"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": tag})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	u := &Updater{
		GitHubAPIBase: srv.URL,
		HTTPClient:    srv.Client(),
		CacheTTL:      5 * time.Minute,
		Now:           func() time.Time { return now },
	}

	t1, err := u.CheckLatest(context.Background(), false)
	if err != nil || t1 != "v0.2.0" {
		t.Fatalf("first CheckLatest = %q, %v", t1, err)
	}
	t2, err := u.CheckLatest(context.Background(), false)
	if err != nil || t2 != "v0.2.0" || calls.Load() != 1 {
		t.Fatalf("expected cached v0.2.0 with 1 call, got %q calls=%d err=%v", t2, calls.Load(), err)
	}
	t3, err := u.ForceCheckLatest(context.Background())
	if err != nil || t3 != "v0.3.0" || calls.Load() != 2 {
		t.Fatalf("expected forced v0.3.0 with 2 calls, got %q calls=%d err=%v", t3, calls.Load(), err)
	}
}
