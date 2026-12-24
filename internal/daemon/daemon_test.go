package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
	"github.com/kevinmost/stream-cab/internal/youtube"
)

type fakeOBS struct {
	mu          sync.Mutex
	status      obs.Status
	splitPath   string
	splitErr    error
	splitCalls  int
	startCalled int
}

func newFakeOBS(st obs.Status) *fakeOBS {
	return &fakeOBS{status: st}
}

func (f *fakeOBS) Status() obs.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeOBS) SetStatus(st obs.Status) {
	f.mu.Lock()
	f.status = st
	f.mu.Unlock()
}

func (f *fakeOBS) StartRecord(_ context.Context) error {
	f.mu.Lock()
	f.startCalled++
	f.mu.Unlock()
	return nil
}

func (f *fakeOBS) SplitRecordFile(_ context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.splitCalls++
	if f.splitErr != nil {
		return "", f.splitErr
	}
	return f.splitPath, nil
}

func (f *fakeOBS) SplitCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.splitCalls
}

func newHeartbeatServer(t *testing.T, desired, repo string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cab_id":          "cab-1",
			"next_poll_sec":   1,
			"desired_version": desired,
			"release_repo":    repo,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestDVR(t *testing.T, ffmpegPath string) (*media.DVRManager, string, string, string) {
	t.Helper()
	base := t.TempDir()
	dvrDir := filepath.Join(base, "dvr")
	clipsDir := filepath.Join(base, "clips")
	spritesDir := filepath.Join(base, "sprites")
	tmpDir := filepath.Join(base, "tmp")
	trackFile := filepath.Join(base, "tracked-dvr-chunks.json")
	for _, dir := range []string{dvrDir, clipsDir, spritesDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if ffmpegPath == "" {
		ffmpegPath = "nonexistent-ffmpeg-bin"
	}
	dvr := media.NewDVRManager(dvrDir, 6*time.Hour, clipsDir, spritesDir, tmpDir, trackFile, ffmpegPath, "nonexistent-ffprobe-bin", nil)
	return dvr, dvrDir, clipsDir, spritesDir
}

func writeFakeChunk(t *testing.T, dvrDir, name string, data []byte, modTime time.Time) string {
	t.Helper()
	p := filepath.Join(dvrDir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write chunk %s: %v", name, err)
	}
	if err := os.Chtimes(p, modTime, modTime); err != nil {
		t.Fatalf("chtimes chunk %s: %v", name, err)
	}
	return p
}

func writeFakeFFmpeg(t *testing.T, payload []byte) string {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "clip-payload.mp4")
	if err := os.WriteFile(srcPath, payload, 0o644); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	scriptPath := filepath.Join(dir, "fake-ffmpeg.sh")
	script := fmt.Sprintf("#!/bin/sh\nout=\"\"\nfor arg in \"$@\"; do out=\"$arg\"; done\ncp %q \"$out\"\n", srcPath)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return scriptPath
}

func TestDefaultUploadHTTPClientHasNoTimeout(t *testing.T) {
	d := New(Config{
		ServerURL: "https://example.invalid",
		CabToken:  "tok",
	}, newFakeOBS(obs.Status{}), nil, nil)
	if d.uploadHTTP == nil {
		t.Fatal("uploadHTTP must not be nil")
	}
	if d.uploadHTTP.Timeout != 0 {
		t.Fatalf("uploadHTTP.Timeout = %v, want 0", d.uploadHTTP.Timeout)
	}
	if d.http.Timeout == 0 {
		t.Fatal("control plane http client should keep a finite timeout")
	}
}

func TestPollOnceTriggersLockstepUpdateWhenIdle(t *testing.T) {
	srv := newHeartbeatServer(t, "v0.6.0", "kevinmost/stream-cab")
	done := make(chan string, 1)
	var appliedRepo, appliedTag atomic.Value

	ag := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "tok",
		DaemonVersion: "v0.5.0",
		HTTPClient:    srv.Client(),
		ApplyUpdate: func(_ context.Context, repo, tag string) error {
			appliedRepo.Store(repo)
			appliedTag.Store(tag)
			return nil
		},
		OnUpdated: func(tag string) {
			done <- tag
		},
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	select {
	case tag := <-done:
		if tag != "v0.6.0" {
			t.Fatalf("OnUpdated tag = %q, want v0.6.0", tag)
		}
		if appliedRepo.Load() != "kevinmost/stream-cab" || appliedTag.Load() != "v0.6.0" {
			t.Fatalf("unexpected ApplyUpdate args: repo=%v tag=%v", appliedRepo.Load(), appliedTag.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for lockstep update")
	}
}

func TestPollOnceDefersUpdateWhileClipOrJobActive(t *testing.T) {
	for _, kind := range []string{"clip", "job"} {
		t.Run(kind, func(t *testing.T) {
			srv := newHeartbeatServer(t, "v0.6.0", "")
			var calls atomic.Int32
			done := make(chan string, 1)

			ag := New(Config{
				ServerURL:     srv.URL,
				CabToken:      "tok",
				DaemonVersion: "v0.5.0",
				HTTPClient:    srv.Client(),
				ApplyUpdate: func(_ context.Context, _, _ string) error {
					calls.Add(1)
					return nil
				},
				OnUpdated: func(tag string) {
					done <- tag
				},
			}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)

			ag.mu.Lock()
			if kind == "clip" {
				ag.activeClips["clip-1"] = struct{}{}
			} else {
				ag.activeJobs["job-1"] = struct{}{}
			}
			ag.mu.Unlock()

			if _, err := ag.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce with active %s: %v", kind, err)
			}
			time.Sleep(80 * time.Millisecond)
			if calls.Load() != 0 {
				t.Fatalf("expected update deferred while %s active, got %d calls", kind, calls.Load())
			}

			ag.mu.Lock()
			if kind == "clip" {
				delete(ag.activeClips, "clip-1")
			} else {
				delete(ag.activeJobs, "job-1")
			}
			ag.mu.Unlock()

			if _, err := ag.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce after %s finish: %v", kind, err)
			}
			select {
			case tag := <-done:
				if tag != "v0.6.0" || calls.Load() != 1 {
					t.Fatalf("unexpected update result: tag=%q calls=%d", tag, calls.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for deferred update")
			}
		})
	}
}

func TestPollOnceSkipsDevAndMatchingVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		desired string
	}{
		{"dev", "dev"},
		{"empty", ""},
		{"matching", "v0.6.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newHeartbeatServer(t, tc.desired, "")
			var calls atomic.Int32
			ag := New(Config{
				ServerURL:     srv.URL,
				CabToken:      "tok",
				DaemonVersion: "v0.6.0",
				HTTPClient:    srv.Client(),
				ApplyUpdate: func(_ context.Context, _, _ string) error {
					calls.Add(1)
					return nil
				},
			}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)
			if _, err := ag.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce: %v", err)
			}
			time.Sleep(80 * time.Millisecond)
			if calls.Load() != 0 {
				t.Fatalf("expected 0 update calls for desired=%q, got %d", tc.desired, calls.Load())
			}
		})
	}
}

func TestPollOnceRespectsRetryCooldown(t *testing.T) {
	srv := newHeartbeatServer(t, "v0.6.0", "")
	var calls atomic.Int32
	failed := make(chan struct{}, 2)

	ag := New(Config{
		ServerURL:           srv.URL,
		CabToken:            "tok",
		DaemonVersion:       "v0.5.0",
		HTTPClient:          srv.Client(),
		UpdateRetryCooldown: 10 * time.Minute,
		ApplyUpdate: func(_ context.Context, _, _ string) error {
			calls.Add(1)
			failed <- struct{}{}
			return errors.New("network timeout")
		},
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), nil, nil)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("first PollOnce: %v", err)
	}
	<-failed
	time.Sleep(80 * time.Millisecond)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("expected cooldown to block immediate retry, got %d calls", calls.Load())
	}
}

func TestPollOnceSendsHeartbeatFields(t *testing.T) {
	dvr, dvrDir, _, _ := newTestDVR(t, "")
	writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("chunk1"), time.Now().Add(-5*time.Minute))

	var gotHB cloudstore.CabHeartbeat
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotHB); err != nil {
			t.Errorf("decode heartbeat: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"next_poll_sec": 3})
	}))
	defer srv.Close()

	d := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "cab-secret",
		DaemonVersion: "v0.6.0",
		HTTPClient:    srv.Client(),
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true, OBSVersion: "5.5.2"}), dvr, nil)

	next, err := d.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if next != 3*time.Second {
		t.Fatalf("next poll = %v, want 3s", next)
	}
	if !gotHB.OBSConnected || !gotHB.RecordingActive || !gotHB.SplitSupported {
		t.Fatalf("unexpected heartbeat flags: %+v", gotHB)
	}
	if gotHB.DVRRetentionHours != 6 || gotHB.DVRChunkCount != 1 {
		t.Fatalf("unexpected DVR stats in heartbeat: %+v", gotHB)
	}
	if gotHB.OBSVersion != "5.5.2" || gotHB.DaemonVersion != "v0.6.0" {
		t.Fatalf("unexpected versions in heartbeat: %+v", gotHB)
	}
}

func TestPollOncePropagatesOBSConfigDrift(t *testing.T) {
	var mu sync.Mutex
	var gotHB cloudstore.CabHeartbeat
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var hb cloudstore.CabHeartbeat
		if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
			t.Errorf("decode heartbeat: %v", err)
		}
		gotHB = hb
		_ = json.NewEncoder(w).Encode(map[string]any{"next_poll_sec": 3})
	}))
	defer srv.Close()

	const warnMsg = "OBS DVR config issue: Automatic File Splitting is disabled. Run stream-cab-daemon.exe configure-obs on the cab PC."
	fake := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: true,
		ProfileChecked:  true,
		SplitConfigOK:   false,
		ConfigWarning:   warnMsg,
	})
	d := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "cab-secret",
		DaemonVersion: "v0.6.3",
		HTTPClient:    srv.Client(),
	}, fake, nil, nil)

	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce (drift): %v", err)
	}
	mu.Lock()
	if gotHB.SplitSupported || gotHB.RecordingError != warnMsg {
		t.Fatalf("expected SplitSupported=false and warning %q, got %+v", warnMsg, gotHB)
	}
	mu.Unlock()

	// Seed a stale runtime split error and verify clearing when OBS profile becomes valid.
	d.mu.Lock()
	d.splitSupported = false
	d.recordingError = splitUnsupportedErrMsg
	d.wasRecording = false
	d.mu.Unlock()

	fake.SetStatus(obs.Status{
		Connected:       true,
		RecordingActive: true,
		ProfileChecked:  true,
		SplitConfigOK:   true,
		ConfigWarning:   "",
	})
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce (recovered): %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !gotHB.SplitSupported || gotHB.RecordingError != "" {
		t.Fatalf("expected SplitSupported=true and empty RecordingError after recovery, got %+v", gotHB)
	}
}

func TestSyncDVRDirectPresignAndTimelineManifest(t *testing.T) {
	dvr, dvrDir, _, spritesDir := newTestDVR(t, "")
	mod := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	chunkPath := writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("mkv-bytes"), mod)
	chunks, err := dvr.ListChunks(context.Background(), "")
	if err != nil || len(chunks) != 1 {
		t.Fatalf("ListChunks = %v, err=%v", chunks, err)
	}
	chunk := chunks[0]
	spriteData := []byte("fake-sprite-jpeg-bytes")
	if err := os.WriteFile(filepath.Join(spritesDir, chunk.ID+".jpg"), spriteData, 0o644); err != nil {
		t.Fatalf("write sprite: %v", err)
	}

	var (
		mu             sync.Mutex
		presignCalls   int
		spritePutCount int
		spritePutAuth  string
		spritePutCT    string
		spritePutBody  []byte
		timelines      []map[string]any
	)
	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		spritePutCount++
		spritePutAuth = r.Header.Get("Authorization")
		spritePutCT = r.Header.Get("Content-Type")
		spritePutBody = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer storageSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/dvr/chunks/" + chunk.ID + "/presign":
			mu.Lock()
			presignCalls++
			mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer cab-secret" {
				t.Errorf("presign missing bearer auth")
			}
			_ = json.NewEncoder(w).Encode(spritePresignResponse{
				DirectUpload:  true,
				SpritePutURL:  storageSrv.URL + "/arcade/cab/sprites/" + chunk.ID + ".jpg",
				SpriteBlobKey: "arcade/cab/sprites/" + chunk.ID + ".jpg",
			})
		case "/daemon/v1/dvr/timeline":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode timeline: %v", err)
			}
			mu.Lock()
			timelines = append(timelines, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"count":1}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	d := New(Config{
		ServerURL:  apiSrv.URL,
		CabToken:   "cab-secret",
		HTTPClient: apiSrv.Client(),
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)

	// First sync uploads sprite and posts timeline manifest.
	d.SyncDVR(context.Background())

	mu.Lock()
	if presignCalls != 1 || spritePutCount != 1 {
		mu.Unlock()
		t.Fatalf("presignCalls=%d spritePutCount=%d, want 1/1", presignCalls, spritePutCount)
	}
	if spritePutAuth != "" || spritePutCT != "image/jpeg" || !bytes.Equal(spritePutBody, spriteData) {
		mu.Unlock()
		t.Fatalf("unexpected direct sprite PUT: auth=%q ct=%q body=%q", spritePutAuth, spritePutCT, spritePutBody)
	}
	if len(timelines) != 1 {
		mu.Unlock()
		t.Fatalf("timeline posts = %d, want 1", len(timelines))
	}
	rawChunks := timelines[0]["chunks"].([]any)
	if len(rawChunks) != 1 {
		mu.Unlock()
		t.Fatalf("manifest chunks = %d, want 1", len(rawChunks))
	}
	entry := rawChunks[0].(map[string]any)
	wantKeys := []string{
		"id", "filename", "start_time", "end_time", "duration_sec", "size_bytes",
		"sprite_blob_key", "sprite_cols", "sprite_rows", "sprite_tile_w",
		"sprite_tile_h", "sprite_interval_sec", "sprite_frames",
	}
	for _, k := range wantKeys {
		if _, ok := entry[k]; !ok {
			mu.Unlock()
			t.Fatalf("timeline chunk missing key %q: %+v", k, entry)
		}
	}
	if entry["sprite_blob_key"] != "arcade/cab/sprites/"+chunk.ID+".jpg" {
		mu.Unlock()
		t.Fatalf("sprite_blob_key = %v, want arcade/cab/sprites/%s.jpg", entry["sprite_blob_key"], chunk.ID)
	}
	mu.Unlock()

	// Second sync reuses cached sprite metadata without re-uploading.
	d.SyncDVR(context.Background())
	mu.Lock()
	if presignCalls != 1 || spritePutCount != 1 || len(timelines) != 2 {
		mu.Unlock()
		t.Fatalf("second sync should reuse sprite cache: presign=%d put=%d timelines=%d", presignCalls, spritePutCount, len(timelines))
	}
	mu.Unlock()

	// Removing chunk prunes spriteCache and pushes empty manifest.
	_ = os.Remove(chunkPath)
	d.SyncDVR(context.Background())

	d.mu.Lock()
	cacheLen := len(d.spriteCache)
	d.mu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("spriteCache len = %d after chunk removal, want 0", cacheLen)
	}
}

func TestSyncDVRServerSpriteFallback(t *testing.T) {
	dvr, dvrDir, _, spritesDir := newTestDVR(t, "")
	writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("mkv-bytes"), time.Now().Add(-5*time.Minute))
	chunks, _ := dvr.ListChunks(context.Background(), "")
	chunk := chunks[0]
	spriteData := []byte("fallback-jpeg")
	if err := os.WriteFile(filepath.Join(spritesDir, chunk.ID+".jpg"), spriteData, 0o644); err != nil {
		t.Fatalf("write sprite: %v", err)
	}

	var (
		fallbackPutBody []byte
		fallbackPutAuth string
		timelineKey     any
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/dvr/chunks/" + chunk.ID + "/presign":
			_ = json.NewEncoder(w).Encode(spritePresignResponse{
				DirectUpload:  false,
				SpriteBlobKey: "arcade/cab/sprites/" + chunk.ID + ".jpg",
			})
		case "/daemon/v1/dvr/chunks/" + chunk.ID + "/sprite":
			fallbackPutAuth = r.Header.Get("Authorization")
			fallbackPutBody, _ = io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"sprite_blob_key": "arcade/cab/sprites/" + chunk.ID + ".jpg",
			})
		case "/daemon/v1/dvr/timeline":
			var body struct {
				Chunks []map[string]any `json:"chunks"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Chunks) == 1 {
				timelineKey = body.Chunks[0]["sprite_blob_key"]
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	d := New(Config{
		ServerURL:  apiSrv.URL,
		CabToken:   "cab-secret",
		HTTPClient: apiSrv.Client(),
	}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)

	d.SyncDVR(context.Background())

	if fallbackPutAuth != "Bearer cab-secret" || !bytes.Equal(fallbackPutBody, spriteData) {
		t.Fatalf("unexpected fallback sprite PUT: auth=%q body=%q", fallbackPutAuth, fallbackPutBody)
	}
	if timelineKey != "arcade/cab/sprites/"+chunk.ID+".jpg" {
		t.Fatalf("timeline sprite_blob_key = %v", timelineKey)
	}
}

func TestCheckAutoSplitWaitsFullIntervalAndTracksErrors(t *testing.T) {
	obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
	obsMock.splitPath = "/obs/2026-12-22 10-00-00.mkv"
	dvr, _, _, _ := newTestDVR(t, "")

	d := New(Config{
		ServerURL:        "https://example.invalid",
		CabToken:         "tok",
		DVRChunkInterval: 5 * time.Minute,
	}, obsMock, dvr, nil)

	// First check when recording becomes active must NOT split immediately.
	d.checkAutoSplit(context.Background())
	if obsMock.SplitCalls() != 0 {
		t.Fatalf("expected 0 splits on initial recording detection, got %d", obsMock.SplitCalls())
	}

	// Simulate interval elapsed -> should split and clear error.
	d.mu.Lock()
	d.lastSplitAt = time.Now().Add(-6 * time.Minute)
	d.mu.Unlock()
	d.checkAutoSplit(context.Background())
	if obsMock.SplitCalls() != 1 {
		t.Fatalf("expected 1 split after interval elapsed, got %d", obsMock.SplitCalls())
	}

	// Failure sets splitSupported=false and recordingError.
	obsMock.mu.Lock()
	obsMock.splitErr = errors.New("not supported")
	obsMock.mu.Unlock()
	d.mu.Lock()
	d.lastSplitAt = time.Now().Add(-6 * time.Minute)
	d.mu.Unlock()
	d.checkAutoSplit(context.Background())

	d.mu.Lock()
	if d.splitSupported || d.recordingError != splitUnsupportedErrMsg {
		d.mu.Unlock()
		t.Fatalf("expected splitSupported=false and recordingError set, got splitSupported=%v err=%q", d.splitSupported, d.recordingError)
	}
	d.mu.Unlock()
}

func TestExecuteCommandSplitNowSuccessAndFailure(t *testing.T) {
	type cmdReport struct {
		Status       string `json:"status"`
		StatusDetail string `json:"status_detail"`
		ErrorMessage string `json:"error_message"`
	}

	t.Run("success", func(t *testing.T) {
		dvr, dvrDir, _, _ := newTestDVR(t, "")
		closedChunk := writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("mkv"), time.Now().Add(-1*time.Minute))
		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		obsMock.splitPath = closedChunk

		var (
			mu          sync.Mutex
			reports     []cmdReport
			timelineHit bool
		)
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/commands/cmd-1/result":
				var rep cmdReport
				_ = json.NewDecoder(r.Body).Decode(&rep)
				mu.Lock()
				reports = append(reports, rep)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case "/daemon/v1/dvr/timeline":
				mu.Lock()
				timelineHit = true
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, obsMock, dvr, nil)
		// Start with splitSupported=false to verify success clears it.
		d.mu.Lock()
		d.splitSupported = false
		d.recordingError = "old error"
		d.mu.Unlock()

		d.executeCommand(context.Background(), cloudstore.Command{
			ID:             "cmd-1",
			Type:           "split_now",
			RequestedBySub: "sub-1",
		})

		mu.Lock()
		defer mu.Unlock()
		if !timelineHit {
			t.Fatal("expected SyncDVR to POST /daemon/v1/dvr/timeline after split_now")
		}
		if len(reports) != 3 {
			t.Fatalf("reports = %+v, want 3 reports", reports)
		}
		if reports[0].Status != "running" || reports[0].StatusDetail != "Splitting active OBS recording chunk…" {
			t.Fatalf("report[0] = %+v", reports[0])
		}
		if reports[1].Status != "running" || reports[1].StatusDetail != "Generating 5-second timeline thumbnails…" {
			t.Fatalf("report[1] = %+v", reports[1])
		}
		if reports[2].Status != "done" || reports[2].StatusDetail != "Live chunk flushed to timeline." {
			t.Fatalf("report[2] = %+v", reports[2])
		}
		d.mu.Lock()
		ok := d.splitSupported && d.recordingError == ""
		d.mu.Unlock()
		if !ok {
			t.Fatal("expected successful split_now to restore splitSupported=true and clear recordingError")
		}
	})

	t.Run("failure", func(t *testing.T) {
		obsMock := newFakeOBS(obs.Status{Connected: true, RecordingActive: true})
		obsMock.splitErr = errors.New("SplitRecordFile unsupported")

		var reports []cmdReport
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/daemon/v1/commands/cmd-2/result" {
				var rep cmdReport
				_ = json.NewDecoder(r.Body).Decode(&rep)
				reports = append(reports, rep)
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, obsMock, nil, nil)

		d.executeCommand(context.Background(), cloudstore.Command{
			ID:   "cmd-2",
			Type: "split_now",
		})

		if len(reports) != 2 || reports[1].Status != "failed" {
			t.Fatalf("reports = %+v, want running then failed", reports)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.splitSupported || d.recordingError != splitUnsupportedErrMsg {
			t.Fatalf("expected splitSupported=false and exact recordingError, got splitSupported=%v err=%q", d.splitSupported, d.recordingError)
		}
	})
}

func TestExecuteClipSinglePresignedAndFallback(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16) // 256 bytes
	fakeFFmpeg := writeFakeFFmpeg(t, payload)

	for _, direct := range []bool{true, false} {
		name := "direct_single_put"
		if !direct {
			name = "server_blob_fallback"
		}
		t.Run(name, func(t *testing.T) {
			dvr, dvrDir, _, _ := newTestDVR(t, fakeFFmpeg)
			end := time.Now().Add(-1 * time.Minute).UTC().Truncate(time.Second)
			writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("source"), end)

			var (
				mu           sync.Mutex
				uploadedBody []byte
				uploadedAuth string
				uploadedCT   string
				progresses   []map[string]any
			)
			storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				uploadedBody = body
				uploadedAuth = r.Header.Get("Authorization")
				uploadedCT = r.Header.Get("Content-Type")
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			defer storageSrv.Close()

			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/daemon/v1/clips/clip-1/claim":
					_ = json.NewEncoder(w).Encode(clipClaimResponse{
						ClipID:    "clip-1",
						StartTime: end.Add(-30 * time.Second),
						EndTime:   end,
						Title:     "Test Clip",
					})
				case "/daemon/v1/clips/clip-1/presign":
					if direct {
						_ = json.NewEncoder(w).Encode(clipPresignResponse{
							DirectUpload: true,
							Multipart:    false,
							PutURL:       storageSrv.URL + "/clip-1.mp4",
							BlobKey:      "arcade/cab/clips/clip-1.mp4",
						})
					} else {
						_ = json.NewEncoder(w).Encode(clipPresignResponse{
							DirectUpload: false,
							BlobKey:      "arcade/cab/clips/clip-1.mp4",
						})
					}
				case "/daemon/v1/clips/clip-1/blob":
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					uploadedBody = body
					uploadedAuth = r.Header.Get("Authorization")
					uploadedCT = r.Header.Get("Content-Type")
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]string{
						"video_blob_key": "arcade/cab/clips/clip-1.mp4",
					})
				case "/daemon/v1/clips/clip-1/progress":
					var p map[string]any
					_ = json.NewDecoder(r.Body).Decode(&p)
					mu.Lock()
					progresses = append(progresses, p)
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer apiSrv.Close()

			d := New(Config{
				ServerURL:  apiSrv.URL,
				CabToken:   "cab-secret",
				HTTPClient: apiSrv.Client(),
			}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)

			d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-1"})

			mu.Lock()
			defer mu.Unlock()
			if !bytes.Equal(uploadedBody, payload) {
				t.Fatalf("uploaded body mismatch: got %d bytes, want %d bytes", len(uploadedBody), len(payload))
			}
			if uploadedCT != "video/mp4" {
				t.Fatalf("Content-Type = %q, want video/mp4", uploadedCT)
			}
			if direct && uploadedAuth != "" {
				t.Fatalf("direct PUT must omit Authorization header, got %q", uploadedAuth)
			}
			if !direct && uploadedAuth != "Bearer cab-secret" {
				t.Fatalf("blob fallback PUT auth = %q, want Bearer cab-secret", uploadedAuth)
			}
			last := progresses[len(progresses)-1]
			if last["status"] != "ready" || last["video_blob_key"] != "arcade/cab/clips/clip-1.mp4" {
				t.Fatalf("final progress = %+v", last)
			}
			if int64(last["size_bytes"].(float64)) != int64(len(payload)) || int64(last["bytes_uploaded"].(float64)) != int64(len(payload)) {
				t.Fatalf("final byte counts = %+v", last)
			}
		})
	}
}

func TestExecuteClipMultipartCompleteAndAbort(t *testing.T) {
	payload := make([]byte, 250)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	fakeFFmpeg := writeFakeFFmpeg(t, payload)

	t.Run("retries_and_completes", func(t *testing.T) {
		dvr, dvrDir, _, _ := newTestDVR(t, fakeFFmpeg)
		end := time.Now().Add(-1 * time.Minute).UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("source"), end)

		var (
			mu           sync.Mutex
			partData     = map[int][]byte{}
			partAttempts = map[int]int{}
			completeReq  struct {
				UploadID string                     `json:"upload_id"`
				BlobKey  string                     `json:"blob_key"`
				Parts    []cloudstore.CompletedPart `json:"parts"`
			}
			abortCalled bool
			finalStatus string
		)
		storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			partNum, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/part/"))
			body, _ := io.ReadAll(r.Body)
			if r.Header.Get("Authorization") != "" {
				t.Errorf("multipart part PUT must not include Authorization header")
			}
			mu.Lock()
			partAttempts[partNum]++
			attempt := partAttempts[partNum]
			if partNum == 2 && attempt == 1 {
				mu.Unlock()
				http.Error(w, "transient error", http.StatusInternalServerError)
				return
			}
			partData[partNum] = body
			mu.Unlock()
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, partNum))
			w.WriteHeader(http.StatusOK)
		}))
		defer storageSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-mp/claim":
				_ = json.NewEncoder(w).Encode(clipClaimResponse{
					ClipID:    "clip-mp",
					StartTime: end.Add(-30 * time.Second),
					EndTime:   end,
				})
			case "/daemon/v1/clips/clip-mp/presign":
				_ = json.NewEncoder(w).Encode(clipPresignResponse{
					DirectUpload: true,
					Multipart:    true,
					UploadID:     "up-123",
					BlobKey:      "arcade/cab/clips/clip-mp.mp4",
					PartSize:     100,
					PartURLs: []string{
						storageSrv.URL + "/part/1",
						storageSrv.URL + "/part/2",
						storageSrv.URL + "/part/3",
					},
				})
			case "/daemon/v1/clips/clip-mp/complete-multipart":
				_ = json.NewDecoder(r.Body).Decode(&completeReq)
				w.WriteHeader(http.StatusOK)
			case "/daemon/v1/clips/clip-mp/abort-multipart":
				mu.Lock()
				abortCalled = true
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case "/daemon/v1/clips/clip-mp/progress":
				var p map[string]any
				_ = json.NewDecoder(r.Body).Decode(&p)
				mu.Lock()
				finalStatus, _ = p["status"].(string)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)
		d.multipartRetryBackoff = time.Millisecond

		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-mp"})

		mu.Lock()
		defer mu.Unlock()
		if abortCalled {
			t.Fatal("abort-multipart must not be called on success")
		}
		if partAttempts[2] != 2 {
			t.Fatalf("part 2 attempts = %d, want 2 (retry once)", partAttempts[2])
		}
		reassembled := append(append(append([]byte(nil), partData[1]...), partData[2]...), partData[3]...)
		if !bytes.Equal(reassembled, payload) {
			t.Fatalf("reassembled multipart bytes mismatch: got %d bytes, want %d bytes", len(reassembled), len(payload))
		}
		if completeReq.UploadID != "up-123" || completeReq.BlobKey != "arcade/cab/clips/clip-mp.mp4" {
			t.Fatalf("complete request header fields = %+v", completeReq)
		}
		if len(completeReq.Parts) != 3 ||
			completeReq.Parts[0] != (cloudstore.CompletedPart{PartNumber: 1, ETag: `"etag-1"`}) ||
			completeReq.Parts[1] != (cloudstore.CompletedPart{PartNumber: 2, ETag: `"etag-2"`}) ||
			completeReq.Parts[2] != (cloudstore.CompletedPart{PartNumber: 3, ETag: `"etag-3"`}) {
			t.Fatalf("complete parts = %+v", completeReq.Parts)
		}
		if finalStatus != "ready" {
			t.Fatalf("final status = %q, want ready", finalStatus)
		}
	})

	t.Run("aborts_on_part_error", func(t *testing.T) {
		dvr, dvrDir, _, _ := newTestDVR(t, fakeFFmpeg)
		end := time.Now().Add(-1 * time.Minute).UTC().Truncate(time.Second)
		writeFakeChunk(t, dvrDir, "2026-12-22 10-00-00.mkv", []byte("source"), end)

		var (
			mu             sync.Mutex
			part2Attempts  int
			completeCalled bool
			abortBody      map[string]any
			finalStatus    string
		)
		storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/part/2" {
				mu.Lock()
				part2Attempts++
				mu.Unlock()
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer storageSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/clips/clip-abort/claim":
				_ = json.NewEncoder(w).Encode(clipClaimResponse{
					ClipID:    "clip-abort",
					StartTime: end.Add(-30 * time.Second),
					EndTime:   end,
				})
			case "/daemon/v1/clips/clip-abort/presign":
				_ = json.NewEncoder(w).Encode(clipPresignResponse{
					DirectUpload: true,
					Multipart:    true,
					UploadID:     "up-abort",
					BlobKey:      "arcade/cab/clips/clip-abort.mp4",
					PartSize:     100,
					PartURLs: []string{
						storageSrv.URL + "/part/1",
						storageSrv.URL + "/part/2",
						storageSrv.URL + "/part/3",
					},
				})
			case "/daemon/v1/clips/clip-abort/complete-multipart":
				mu.Lock()
				completeCalled = true
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case "/daemon/v1/clips/clip-abort/abort-multipart":
				_ = json.NewDecoder(r.Body).Decode(&abortBody)
				w.WriteHeader(http.StatusOK)
			case "/daemon/v1/clips/clip-abort/progress":
				var p map[string]any
				_ = json.NewDecoder(r.Body).Decode(&p)
				mu.Lock()
				finalStatus, _ = p["status"].(string)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)
		d.multipartRetryBackoff = time.Millisecond

		d.executeClip(context.Background(), cloudstore.Clip{ID: "clip-abort"})

		mu.Lock()
		defer mu.Unlock()
		if part2Attempts != 3 {
			t.Fatalf("part 2 attempts = %d, want 3", part2Attempts)
		}
		if completeCalled {
			t.Fatal("complete-multipart must not be called when a part fails")
		}
		if abortBody["upload_id"] != "up-abort" || abortBody["blob_key"] != "arcade/cab/clips/clip-abort.mp4" {
			t.Fatalf("abort body = %+v", abortBody)
		}
		if finalStatus != "failed" {
			t.Fatalf("final status = %q, want failed", finalStatus)
		}
	})
}

func TestExecuteJobUploadsExtractedClipToYouTube(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		dvr, _, clipsDir, _ := newTestDVR(t, "")
		clipBytes := []byte("extracted-clip-mp4-data-for-youtube")
		if err := os.WriteFile(filepath.Join(clipsDir, "clip-yt-1.mp4"), clipBytes, 0o644); err != nil {
			t.Fatalf("write clip: %v", err)
		}

		var (
			mu             sync.Mutex
			initMeta       map[string]any
			uploadedBytes  []byte
			progressEvents []map[string]any
		)
		var ytSrv *httptest.Server
		ytSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/init":
				if r.Header.Get("Authorization") != "Bearer yt-access-tok" {
					t.Errorf("init auth = %q", r.Header.Get("Authorization"))
				}
				_ = json.NewDecoder(r.Body).Decode(&initMeta)
				w.Header().Set("Location", ytSrv.URL+"/upload/sess-1")
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPut && r.URL.Path == "/upload/sess-1":
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				uploadedBytes = body
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]string{"id": "yt-vid-999"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer ytSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/jobs/job-1/claim":
				_ = json.NewEncoder(w).Encode(claimResponse{
					JobID:       "job-1",
					ClipID:      "clip-yt-1",
					Title:       "Arcade Set",
					AccessToken: "yt-access-tok",
				})
			case "/daemon/v1/jobs/job-1/progress":
				var p map[string]any
				_ = json.NewDecoder(r.Body).Decode(&p)
				mu.Lock()
				progressEvents = append(progressEvents, p)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		ytUploader := &youtube.Uploader{
			HTTPClient:    ytSrv.Client(),
			UploadInitURL: ytSrv.URL + "/init",
			ChunkSize:     1024 * 1024,
		}
		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, ytUploader)

		d.executeJob(context.Background(), cloudstore.Job{ID: "job-1", DurationSec: 1200})

		mu.Lock()
		defer mu.Unlock()
		if !bytes.Equal(uploadedBytes, clipBytes) {
			t.Fatalf("youtube uploaded bytes = %q, want %q", uploadedBytes, clipBytes)
		}
		snippet := initMeta["snippet"].(map[string]any)
		if snippet["title"] != "Arcade Set" || snippet["description"] != "Exported from Stream Cab DVR." {
			t.Fatalf("unexpected YouTube snippet: %+v", snippet)
		}
		last := progressEvents[len(progressEvents)-1]
		if last["status"] != "done" || last["youtube_video_id"] != "yt-vid-999" {
			t.Fatalf("final job progress = %+v", last)
		}
		if int64(last["duration_sec"].(float64)) != 1200 {
			t.Fatalf("duration_sec = %v, want 1200 (no forced trim)", last["duration_sec"])
		}
	})

	t.Run("missing_clip_file", func(t *testing.T) {
		dvr, _, _, _ := newTestDVR(t, "")
		var last map[string]any
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/daemon/v1/jobs/job-missing/claim":
				_ = json.NewEncoder(w).Encode(claimResponse{
					JobID:       "job-missing",
					ClipID:      "no-such-clip",
					Title:       "Missing",
					AccessToken: "yt-access-tok",
				})
			case "/daemon/v1/jobs/job-missing/progress":
				_ = json.NewDecoder(r.Body).Decode(&last)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		d := New(Config{
			ServerURL:  apiSrv.URL,
			CabToken:   "cab-secret",
			HTTPClient: apiSrv.Client(),
		}, newFakeOBS(obs.Status{Connected: true, RecordingActive: true}), dvr, nil)

		d.executeJob(context.Background(), cloudstore.Job{ID: "job-missing"})

		if last["status"] != "failed" || last["error_code"] != "missing_file" {
			t.Fatalf("progress = %+v, want failed/missing_file", last)
		}
		if last["error_message"] != "The extracted clip file is no longer on the cab PC." {
			t.Fatalf("error_message = %q", last["error_message"])
		}
	})
}

func TestPollOnceReportsOBSRecordingErrorWhenNotRecording(t *testing.T) {
	var (
		mu    sync.Mutex
		gotHB cloudstore.CabHeartbeat
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/daemon/v1/heartbeat" {
			http.NotFound(w, r)
			return
		}
		var hb cloudstore.CabHeartbeat
		_ = json.NewDecoder(r.Body).Decode(&hb)
		mu.Lock()
		gotHB = hb
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"cab_id": "cab-1", "next_poll_sec": 10})
	}))
	defer apiSrv.Close()

	obsMock := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: false,
		Error:           "OBS StartRecord failed (code 500): disk full",
	})
	d := New(Config{
		ServerURL:  apiSrv.URL,
		CabToken:   "tok",
		HTTPClient: apiSrv.Client(),
	}, obsMock, nil, nil)

	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	mu.Lock()
	hb := gotHB
	mu.Unlock()
	if hb.RecordingActive || hb.RecordingError != "OBS StartRecord failed (code 500): disk full" {
		t.Fatalf("expected OBS error in heartbeat while not recording, got %+v", hb)
	}

	// Once recording resumes, obs.Error must no longer be surfaced.
	obsMock.SetStatus(obs.Status{
		Connected:       true,
		RecordingActive: true,
		Error:           "stale error",
	})
	if _, err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce after recovery: %v", err)
	}
	mu.Lock()
	hb = gotHB
	mu.Unlock()
	if !hb.RecordingActive || hb.RecordingError != "" {
		t.Fatalf("expected empty RecordingError once recording is active, got %+v", hb)
	}
}

func TestSplitActiveChunkDoesNotMarkUnsupportedWhenNotRecording(t *testing.T) {
	obsMock := newFakeOBS(obs.Status{
		Connected:       true,
		RecordingActive: false,
	})
	obsMock.splitErr = errors.New("OBS recording is not active")

	d := New(Config{
		ServerURL: "https://example.invalid",
		CabToken:  "tok",
	}, obsMock, nil, nil)

	if _, err := d.splitActiveChunk(context.Background()); err == nil {
		t.Fatal("expected splitActiveChunk to return error when recording is inactive")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.splitSupported || d.recordingError != "" {
		t.Fatalf("expected splitSupported=true and empty recordingError when not recording, got splitSupported=%v err=%q", d.splitSupported, d.recordingError)
	}
}
