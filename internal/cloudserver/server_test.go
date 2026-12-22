package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/agent"
	"github.com/kevinmost/piu-yt-uploader/internal/auth"
	"github.com/kevinmost/piu-yt-uploader/internal/cloudstore"
	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
	"github.com/kevinmost/piu-yt-uploader/internal/media"
	"github.com/kevinmost/piu-yt-uploader/internal/obs"
	"github.com/kevinmost/piu-yt-uploader/internal/youtube"
)

type mockAgentOBS struct {
	mu        sync.Mutex
	replayDir string
	savedFile string
}

func (m *mockAgentOBS) Status() obs.Status {
	return obs.Status{Connected: true, ReplayBufferActive: true, OBSVersion: "5.5.0"}
}

func (m *mockAgentOBS) SaveReplayBuffer(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := filepath.Join(m.replayDir, "Replay-triggered.mp4")
	if err := os.WriteFile(p, []byte("triggered-replay-video-bytes"), 0o644); err != nil {
		return "", err
	}
	m.savedFile = p
	return p, nil
}

func TestMultiCabAllowlistsTriggerAndDirectAgentUpload(t *testing.T) {
	dir := t.TempDir()
	replayDir := filepath.Join(dir, "obs-replays")
	_ = os.MkdirAll(replayDir, 0o755)

	// Mock Google OAuth + YouTube Resumable Upload API.
	// Authorization code selects which Google user signs in.
	var mockGoogle *httptest.Server
	mockGoogle = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			code := r.FormValue("code")
			if code == "" {
				code = "refreshed"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + code,
				"refresh_token": "ref-" + code,
				"expires_in":    3600,
			})
		case "/userinfo":
			tok := r.Header.Get("Authorization")
			users := map[string]map[string]any{
				"Bearer tok-admin":    {"sub": "sub-admin", "email": "admin@example.com", "name": "Admin"},
				"Bearer tok-alice":    {"sub": "sub-alice", "email": "alice@example.com", "name": "Alice"},
				"Bearer tok-officer":  {"sub": "sub-officer", "email": "officer@example.com", "name": "Officer"},
				"Bearer tok-stranger": {"sub": "sub-stranger", "email": "stranger@example.com", "name": "Stranger"},
			}
			u, ok := users[tok]
			if !ok {
				http.Error(w, "unknown token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(u)
		case "/yt-upload":
			w.Header().Set("Location", mockGoogle.URL+"/yt-session/1")
			w.WriteHeader(http.StatusOK)
		case "/yt-session/1":
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"yt_direct_777"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	key, _ := crypto.LoadOrCreateKey("", filepath.Join(dir, "secret.key"))
	box, _ := crypto.NewBox(key)
	st, err := cloudstore.OpenSQLite(filepath.Join(dir, "cloud.db"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()

	googleClient := &auth.GoogleClient{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://cloud.local/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	cloudSrv := New(st, blobs, googleClient, Config{
		GlobalAdmins:  []string{"admin@example.com"},
		SessionTTL:    24 * time.Hour,
		IdlePollSec:   15,
		ActivePollSec: 2,
	})
	httpSrv := httptest.NewServer(cloudSrv)
	defer httpSrv.Close()

	loginAs := func(code string) *http.Client {
		jar, _ := cookiejar.New(nil)
		cl := &http.Client{
			Jar: jar,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		lr, err := cl.Get(httpSrv.URL + "/auth/google/login")
		if err != nil {
			t.Fatalf("login %s: %v", code, err)
		}
		_ = lr.Body.Close()
		loc, _ := lr.Location()
		cb, err := cl.Get(httpSrv.URL + "/auth/google/callback?code=" + code + "&state=" + loc.Query().Get("state"))
		if err != nil {
			t.Fatalf("callback %s: %v", code, err)
		}
		_ = cb.Body.Close()
		return cl
	}

	adminClient := loginAs("admin")
	aliceClient := loginAs("alice")
	officerClient := loginAs("officer")
	strangerClient := loginAs("stranger")

	// 1. Global admin creates a cab with separate allowed_emails (alice) and trigger_emails (officer).
	createBody := `{"id":"club-cab-1","name":"Club PIU #1","allowed_emails":["alice@example.com"],"trigger_emails":["officer@example.com"]}`
	resp, err := adminClient.Post(httpSrv.URL+"/api/admin/cabs", "application/json", bytes.NewBufferString(createBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cab failed: status=%v err=%v", resp.StatusCode, err)
	}
	var created struct {
		CabToken string `json:"cab_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if created.CabToken == "" {
		t.Fatal("expected cab_token on cab creation")
	}

	// 2. Stranger is blocked from listing replays and triggering saves.
	sResp, _ := strangerClient.Get(httpSrv.URL + "/api/cabs/club-cab-1/replays")
	_ = sResp.Body.Close()
	if sResp.StatusCode != http.StatusForbidden {
		t.Fatalf("stranger replays = %d, want 403", sResp.StatusCode)
	}

	// 3. Alice (allowed_emails only) is blocked from triggering remote OBS save.
	aTrig, _ := aliceClient.Post(httpSrv.URL+"/api/cabs/club-cab-1/trigger-save", "application/json", nil)
	_ = aTrig.Body.Close()
	if aTrig.StatusCode != http.StatusForbidden {
		t.Fatalf("alice trigger-save = %d, want 403", aTrig.StatusCode)
	}

	// 4. Bring up outbound Cab Agent and send initial heartbeat so cab is Online.
	obsMock := &mockAgentOBS{replayDir: replayDir}
	lib := media.NewLibrary(replayDir, 48*time.Hour, 20, filepath.Join(dir, "thumbs"), filepath.Join(dir, "preview"), "nonexistent-ffmpeg", "nonexistent-ffprobe", nil)
	ytUploader := &youtube.Uploader{
		HTTPClient:    mockGoogle.Client(),
		UploadInitURL: mockGoogle.URL + "/yt-upload",
		ChunkSize:     1024 * 1024,
	}
	cabAgent := agent.New(agent.Config{
		ServerURL:    httpSrv.URL,
		CabToken:     created.CabToken,
		AgentVersion: "v0.2.0-test",
		HTTPClient:   httpSrv.Client(),
	}, obsMock, lib, nil, ytUploader)

	if _, err := cabAgent.PollOnce(context.Background()); err != nil {
		t.Fatalf("initial agent heartbeat: %v", err)
	}

	// 5. Officer (on trigger_emails) triggers a remote OBS replay save.
	oTrig, err := officerClient.Post(httpSrv.URL+"/api/cabs/club-cab-1/trigger-save", "application/json", nil)
	if err != nil || oTrig.StatusCode != http.StatusAccepted {
		t.Fatalf("officer trigger-save = %d (err=%v), want 202", oTrig.StatusCode, err)
	}
	var trigRes struct {
		Command cloudstore.Command `json:"command"`
	}
	_ = json.NewDecoder(oTrig.Body).Decode(&trigRes)
	_ = oTrig.Body.Close()

	// Agent polls, receives save_replay command, triggers OBS, and syncs replay metadata.
	if _, err := cabAgent.PollOnce(context.Background()); err != nil {
		t.Fatalf("agent poll for command: %v", err)
	}

	// Wait for command to finish.
	deadline := time.Now().Add(3 * time.Second)
	var replayID string
	for time.Now().Before(deadline) {
		cr, _ := officerClient.Get(httpSrv.URL + "/api/commands/" + trigRes.Command.ID)
		var cp struct {
			Command cloudstore.Command `json:"command"`
		}
		_ = json.NewDecoder(cr.Body).Decode(&cp)
		_ = cr.Body.Close()
		if cp.Command.Status == cloudstore.CommandDone {
			replayID = cp.Command.ResultReplayID
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if replayID == "" {
		t.Fatal("timed out waiting for save_replay command to complete")
	}

	// 6. Alice sees the synced replay and queues an upload to her personal YouTube.
	upResp, err := aliceClient.Post(httpSrv.URL+"/api/cabs/club-cab-1/replays/"+replayID+"/upload", "application/json", nil)
	if err != nil || upResp.StatusCode != http.StatusAccepted {
		t.Fatalf("alice upload = %d (err=%v), want 202", upResp.StatusCode, err)
	}
	_ = upResp.Body.Close()

	// Agent polls, claims job (getting short-lived access token), uploads directly to mock YouTube!
	if _, err := cabAgent.PollOnce(context.Background()); err != nil {
		t.Fatalf("agent poll for job: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	var completedJob *cloudstore.Job
	for time.Now().Before(deadline) {
		mr, _ := aliceClient.Get(httpSrv.URL + "/api/me")
		var mp struct {
			Jobs []cloudstore.Job `json:"jobs"`
		}
		_ = json.NewDecoder(mr.Body).Decode(&mp)
		_ = mr.Body.Close()
		if len(mp.Jobs) == 1 && mp.Jobs[0].Status == cloudstore.JobStatusDone {
			j := mp.Jobs[0]
			completedJob = &j
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if completedJob == nil {
		t.Fatal("timed out waiting for direct agent upload to complete")
	}
	if completedJob.YouTubeVideoID != "yt_direct_777" {
		t.Fatalf("youtube_video_id = %q, want yt_direct_777", completedJob.YouTubeVideoID)
	}
}
