package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/auth"
	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
	"github.com/kevinmost/piu-yt-uploader/internal/jobs"
	"github.com/kevinmost/piu-yt-uploader/internal/media"
	"github.com/kevinmost/piu-yt-uploader/internal/obs"
	"github.com/kevinmost/piu-yt-uploader/internal/store"
	"github.com/kevinmost/piu-yt-uploader/internal/youtube"
)

type fakeOBSStatus struct{}

func (fakeOBSStatus) Status() obs.Status {
	return obs.Status{Connected: true, ReplayBufferActive: true}
}

func TestEndToEndLoginBrowsePreviewAndUpload(t *testing.T) {
	dir := t.TempDir()
	replayDir := filepath.Join(dir, "replays")
	if err := os.MkdirAll(replayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	replayBytes := []byte("fake-piu-replay-mp4-video-content")
	replayFile := filepath.Join(replayDir, "Replay-test.mp4")
	if err := os.WriteFile(replayFile, replayBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Mock Google OAuth + YouTube Resumable Upload API.
	var mockGoogle *httptest.Server
	mockGoogle = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-ok",
				"refresh_token": "refresh-ok",
				"expires_in":    3600,
				"token_type":    "Bearer",
			})
		case "/userinfo":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":   "google-user-1",
				"email": "kevin@example.com",
				"name":  "Kevin",
			})
		case "/yt-upload":
			w.Header().Set("Location", mockGoogle.URL+"/yt-session/1")
			w.WriteHeader(http.StatusOK)
		case "/yt-session/1":
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"yt_abc123"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	key, err := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "app.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://example.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}
	uploader := &youtube.Uploader{
		HTTPClient:    mockGoogle.Client(),
		UploadInitURL: mockGoogle.URL + "/yt-upload",
		ChunkSize:     1024 * 1024,
	}
	lib := media.NewLibrary(replayDir, 48*time.Hour, 20, filepath.Join(dir, "thumbs"), filepath.Join(dir, "preview"), "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	jobMgr := jobs.NewManager(st, googleClient, nil, uploader, "PIU Replay", time.UTC, 1, nil)
	jobMgr.Start(ctx)

	webSrv := NewServer(st, googleClient, jobMgr, lib, fakeOBSStatus{}, 24*time.Hour, false, nil)
	appSrv := httptest.NewServer(webSrv)
	defer appSrv.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Public pages load without authentication.
	for _, p := range []string{"/", "/privacy", "/healthz"} {
		resp, err := client.Get(appSrv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, resp.StatusCode)
		}
	}

	// 2. Unauthenticated replay listing must be rejected (and old /api/export no longer exists).
	resp, err := client.Get(appSrv.URL + "/api/replays")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/replays = %d, want 401", resp.StatusCode)
	}

	// 3. Complete Google OAuth login -> callback.
	loginResp, err := client.Get(appSrv.URL + "/auth/google/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = loginResp.Body.Close()
	loc, err := loginResp.Location()
	if err != nil {
		t.Fatalf("login redirect location: %v", err)
	}
	state := loc.Query().Get("state")

	cbResp, err := client.Get(appSrv.URL + "/auth/google/callback?code=fake-code&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound || cbResp.Header.Get("Location") != "/" {
		t.Fatalf("callback redirect = %d %q, want 302 /", cbResp.StatusCode, cbResp.Header.Get("Location"))
	}

	// 4. List saved replays.
	listResp, err := client.Get(appSrv.URL + "/api/replays")
	if err != nil {
		t.Fatal(err)
	}
	var listPayload struct {
		Replays []media.Replay `json:"replays"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listPayload)
	_ = listResp.Body.Close()
	if len(listPayload.Replays) != 1 {
		t.Fatalf("got %d replays, want 1", len(listPayload.Replays))
	}
	replayID := listPayload.Replays[0].ID

	// 5. Stream preview video via HTTP Range request.
	rangeReq, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/api/replays/"+replayID+"/video", nil)
	rangeReq.Header.Set("Range", "bytes=0-9")
	vidResp, err := client.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	vidBody, _ := io.ReadAll(vidResp.Body)
	_ = vidResp.Body.Close()
	if vidResp.StatusCode != http.StatusPartialContent || string(vidBody) != string(replayBytes[:10]) {
		t.Fatalf("preview Range response = %d %q, want 206 %q", vidResp.StatusCode, string(vidBody), string(replayBytes[:10]))
	}
	if vidResp.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("preview Cache-Control = %q, want private, no-store", vidResp.Header.Get("Cache-Control"))
	}

	// 6. Upload selected replay and wait for background YouTube upload to finish.
	upResp, err := client.Post(appSrv.URL+"/api/replays/"+replayID+"/upload", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(upResp.Body)
		t.Fatalf("POST /api/replays/{id}/upload = %d (%s), want 202", upResp.StatusCode, string(body))
	}

	deadline := time.Now().Add(3 * time.Second)
	var doneJob *store.Job
	for time.Now().Before(deadline) {
		meResp, err := client.Get(appSrv.URL + "/api/me")
		if err != nil {
			t.Fatal(err)
		}
		var me struct {
			Authenticated bool        `json:"authenticated"`
			Jobs          []store.Job `json:"jobs"`
		}
		_ = json.NewDecoder(meResp.Body).Decode(&me)
		_ = meResp.Body.Close()

		if me.Authenticated && len(me.Jobs) == 1 && me.Jobs[0].Status == store.JobStatusDone {
			j := me.Jobs[0]
			doneJob = &j
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	if doneJob == nil {
		t.Fatal("timed out waiting for upload job to reach status=done")
	}
	if doneJob.YouTubeVideoID != "yt_abc123" {
		t.Fatalf("youtube_video_id = %q, want yt_abc123", doneJob.YouTubeVideoID)
	}
}
