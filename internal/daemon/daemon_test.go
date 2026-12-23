package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/obs"
)

type fakeOBS struct{}

func (fakeOBS) Status() obs.Status { return obs.Status{Connected: true, ReplayBufferActive: true} }
func (fakeOBS) SaveReplayBuffer(_ context.Context) (string, error) {
	return "", errors.New("unused")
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

func TestPollOnceTriggersLockstepUpdateWhenIdle(t *testing.T) {
	srv := newHeartbeatServer(t, "v0.3.0", "kevinmost/stream-cab")
	done := make(chan string, 1)
	var appliedRepo, appliedTag atomic.Value

	ag := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "tok",
		DaemonVersion: "v0.2.0",
		HTTPClient:    srv.Client(),
		ApplyUpdate: func(_ context.Context, repo, tag string) error {
			appliedRepo.Store(repo)
			appliedTag.Store(tag)
			return nil
		},
		OnUpdated: func(tag string) {
			done <- tag
		},
	}, fakeOBS{}, nil, nil, nil)

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	select {
	case tag := <-done:
		if tag != "v0.3.0" {
			t.Fatalf("OnUpdated tag = %q, want v0.3.0", tag)
		}
		if appliedRepo.Load() != "kevinmost/stream-cab" || appliedTag.Load() != "v0.3.0" {
			t.Fatalf("unexpected ApplyUpdate args: repo=%v tag=%v", appliedRepo.Load(), appliedTag.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for lockstep update")
	}
}

func TestPollOnceDefersUpdateWhileJobActive(t *testing.T) {
	srv := newHeartbeatServer(t, "v0.3.0", "")
	var calls atomic.Int32
	done := make(chan string, 1)

	ag := New(Config{
		ServerURL:     srv.URL,
		CabToken:      "tok",
		DaemonVersion: "v0.2.0",
		HTTPClient:    srv.Client(),
		ApplyUpdate: func(_ context.Context, _, tag string) error {
			calls.Add(1)
			return nil
		},
		OnUpdated: func(tag string) {
			done <- tag
		},
	}, fakeOBS{}, nil, nil, nil)

	// Simulate an active upload job.
	ag.mu.Lock()
	ag.activeJobs["job-1"] = struct{}{}
	ag.mu.Unlock()

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce with active job: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("expected update deferred while job active, got %d calls", calls.Load())
	}

	// Finish job -> next idle heartbeat should trigger update.
	ag.mu.Lock()
	delete(ag.activeJobs, "job-1")
	ag.mu.Unlock()

	if _, err := ag.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce after job finish: %v", err)
	}
	select {
	case tag := <-done:
		if tag != "v0.3.0" || calls.Load() != 1 {
			t.Fatalf("unexpected update result: tag=%q calls=%d", tag, calls.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for deferred update")
	}
}

func TestPollOnceSkipsDevAndMatchingVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		desired string
	}{
		{"dev", "dev"},
		{"empty", ""},
		{"matching", "v0.2.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newHeartbeatServer(t, tc.desired, "")
			var calls atomic.Int32
			ag := New(Config{
				ServerURL:     srv.URL,
				CabToken:      "tok",
				DaemonVersion: "v0.2.0",
				HTTPClient:    srv.Client(),
				ApplyUpdate: func(_ context.Context, _, _ string) error {
					calls.Add(1)
					return nil
				},
			}, fakeOBS{}, nil, nil, nil)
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
	srv := newHeartbeatServer(t, "v0.3.0", "")
	var calls atomic.Int32
	failed := make(chan struct{}, 2)

	ag := New(Config{
		ServerURL:           srv.URL,
		CabToken:            "tok",
		DaemonVersion:       "v0.2.0",
		HTTPClient:          srv.Client(),
		UpdateRetryCooldown: 10 * time.Minute,
		ApplyUpdate: func(_ context.Context, _, _ string) error {
			calls.Add(1)
			failed <- struct{}{}
			return errors.New("network timeout")
		},
	}, fakeOBS{}, nil, nil, nil)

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

func newTestReplayAndLib(t *testing.T, withThumb, withTimelapse bool) (media.Replay, *media.Library, []byte, []byte) {
	t.Helper()
	base := t.TempDir()
	replayDir := filepath.Join(base, "replays")
	thumbsDir := filepath.Join(base, "thumbs")
	previewDir := filepath.Join(base, "preview")
	for _, dir := range []string{replayDir, thumbsDir, previewDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	replay := media.Replay{
		ID:          "rep-123",
		Filename:    "Replay 2026-12-22 10-00-00.mkv",
		Path:        filepath.Join(replayDir, "Replay 2026-12-22 10-00-00.mkv"),
		SizeBytes:   4096,
		DurationSec: 420.5,
		RecordedAt:  time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	}

	var thumbData, tlData []byte
	if withThumb {
		thumbData = []byte("fake-jpeg-bytes-123")
		if err := os.WriteFile(filepath.Join(thumbsDir, replay.ID+".jpg"), thumbData, 0o644); err != nil {
			t.Fatalf("write thumb: %v", err)
		}
	}
	if withTimelapse {
		tlData = []byte("fake-mp4-timelapse-payload-456789")
		if err := os.WriteFile(filepath.Join(previewDir, "tl-"+replay.ID+".mp4"), tlData, 0o644); err != nil {
			t.Fatalf("write timelapse: %v", err)
		}
	}

	// Pass non-existent ffmpeg/ffprobe binaries so missing assets fail fast instead of shelling out.
	lib := media.NewLibrary(replayDir, 48*time.Hour, 20, thumbsDir, previewDir, "nonexistent-ffmpeg-bin", "nonexistent-ffprobe-bin", nil)
	return replay, lib, thumbData, tlData
}

func TestSyncSingleReplayDirectPresignedUpload(t *testing.T) {
	replay, lib, thumbData, tlData := newTestReplayAndLib(t, true, true)

	type putRecord struct {
		path          string
		method        string
		authHeader    string
		contentType   string
		contentLength int64
		body          []byte
	}
	var (
		mu   sync.Mutex
		puts []putRecord
	)
	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		puts = append(puts, putRecord{
			path:          r.URL.Path,
			method:        r.Method,
			authHeader:    r.Header.Get("Authorization"),
			contentType:   r.Header.Get("Content-Type"),
			contentLength: r.ContentLength,
			body:          body,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer storageSrv.Close()

	var (
		presignCalled bool
		commitCalled  bool
		presignBody   presignRequest
		commitBody    completeReplayRequest
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/replays/" + replay.ID + "/presign":
			presignCalled = true
			if r.Method != http.MethodPost {
				t.Errorf("presign method = %s, want POST", r.Method)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer cab-secret" {
				t.Errorf("presign Authorization = %q, want Bearer cab-secret", got)
			}
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("presign Content-Type = %q, want application/json", got)
			}
			if err := json.NewDecoder(r.Body).Decode(&presignBody); err != nil {
				t.Errorf("decode presign request: %v", err)
			}
			_ = json.NewEncoder(w).Encode(presignResponse{
				DirectUpload:     true,
				ThumbPutURL:      storageSrv.URL + "/bucket/thumbs/rep-123.jpg?sig=abc",
				ThumbBlobKey:     "thumbs/rep-123.jpg",
				TimelapsePutURL:  storageSrv.URL + "/bucket/previews/tl-rep-123.mp4?sig=def",
				TimelapseBlobKey: "previews/tl-rep-123.mp4",
			})
		case "/daemon/v1/replays/" + replay.ID:
			commitCalled = true
			if r.Method != http.MethodPost {
				t.Errorf("commit method = %s, want POST", r.Method)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer cab-secret" {
				t.Errorf("commit Authorization = %q, want Bearer cab-secret", got)
			}
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("commit Content-Type = %q, want application/json", got)
			}
			if err := json.NewDecoder(r.Body).Decode(&commitBody); err != nil {
				t.Errorf("decode commit request: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected API path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	d := New(Config{
		ServerURL:  apiSrv.URL,
		CabToken:   "cab-secret",
		HTTPClient: apiSrv.Client(),
	}, fakeOBS{}, lib, nil, nil)

	if err := d.syncSingleReplay(context.Background(), replay); err != nil {
		t.Fatalf("syncSingleReplay: %v", err)
	}

	if !presignCalled || !commitCalled {
		t.Fatalf("expected both presign and commit called; presign=%v commit=%v", presignCalled, commitCalled)
	}
	if !presignBody.HasThumb || !presignBody.HasTimelapse {
		t.Fatalf("presign body = %+v, want both true", presignBody)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(puts) != 2 {
		t.Fatalf("expected 2 PUT requests, got %d", len(puts))
	}
	wantPuts := []struct {
		path        string
		contentType string
		body        []byte
	}{
		{"/bucket/thumbs/rep-123.jpg", "image/jpeg", thumbData},
		{"/bucket/previews/tl-rep-123.mp4", "video/mp4", tlData},
	}
	for i, want := range wantPuts {
		got := puts[i]
		if got.method != http.MethodPut {
			t.Errorf("put[%d] method = %s, want PUT", i, got.method)
		}
		if got.path != want.path {
			t.Errorf("put[%d] path = %q, want %q", i, got.path, want.path)
		}
		if got.authHeader != "" {
			t.Errorf("put[%d] must NOT send Authorization header, got %q", i, got.authHeader)
		}
		if got.contentType != want.contentType {
			t.Errorf("put[%d] Content-Type = %q, want %q", i, got.contentType, want.contentType)
		}
		if got.contentLength != int64(len(want.body)) {
			t.Errorf("put[%d] Content-Length = %d, want %d", i, got.contentLength, len(want.body))
		}
		if !bytes.Equal(got.body, want.body) {
			t.Errorf("put[%d] body = %q, want %q", i, got.body, want.body)
		}
	}

	if commitBody.Meta.ID != replay.ID || commitBody.Meta.Filename != replay.Filename || commitBody.Meta.SizeBytes != replay.SizeBytes {
		t.Fatalf("commit meta mismatch: got %+v", commitBody.Meta)
	}
	if commitBody.ThumbBlobKey != "thumbs/rep-123.jpg" {
		t.Errorf("thumb_blob_key = %q, want thumbs/rep-123.jpg", commitBody.ThumbBlobKey)
	}
	if commitBody.PreviewBlobKey != "previews/tl-rep-123.mp4" {
		t.Errorf("preview_blob_key = %q, want previews/tl-rep-123.mp4", commitBody.PreviewBlobKey)
	}
}

func TestSyncSingleReplayDirectOmitsMissingBlobKeys(t *testing.T) {
	replay, lib, _, _ := newTestReplayAndLib(t, true, false)

	var putCount atomic.Int32
	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		putCount.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("direct PUT must not include Authorization header")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer storageSrv.Close()

	var rawCommit map[string]any
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/replays/" + replay.ID + "/presign":
			var req presignRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !req.HasThumb || req.HasTimelapse {
				t.Errorf("presign request = %+v, want has_thumb=true has_timelapse=false", req)
			}
			_ = json.NewEncoder(w).Encode(presignResponse{
				DirectUpload:     true,
				ThumbPutURL:      storageSrv.URL + "/thumb",
				ThumbBlobKey:     "thumbs/rep-123.jpg",
				TimelapsePutURL:  storageSrv.URL + "/timelapse",
				TimelapseBlobKey: "previews/tl-rep-123.mp4",
			})
		case "/daemon/v1/replays/" + replay.ID:
			_ = json.NewDecoder(r.Body).Decode(&rawCommit)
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
	}, fakeOBS{}, lib, nil, nil)

	if err := d.syncSingleReplay(context.Background(), replay); err != nil {
		t.Fatalf("syncSingleReplay: %v", err)
	}
	if putCount.Load() != 1 {
		t.Fatalf("expected 1 PUT request (thumb only), got %d", putCount.Load())
	}
	if got := rawCommit["thumb_blob_key"]; got != "thumbs/rep-123.jpg" {
		t.Fatalf("thumb_blob_key = %v, want thumbs/rep-123.jpg", got)
	}
	if _, exists := rawCommit["preview_blob_key"]; exists {
		t.Fatalf("expected preview_blob_key to be omitted, got %v", rawCommit["preview_blob_key"])
	}
}

func TestSyncSingleReplayDirectPutFailureReturnsError(t *testing.T) {
	replay, lib, _, _ := newTestReplayAndLib(t, true, true)

	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "signature mismatch", http.StatusForbidden)
	}))
	defer storageSrv.Close()

	var commitCalled atomic.Bool
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/replays/" + replay.ID + "/presign":
			_ = json.NewEncoder(w).Encode(presignResponse{
				DirectUpload:     true,
				ThumbPutURL:      storageSrv.URL + "/thumb",
				ThumbBlobKey:     "thumbs/rep-123.jpg",
				TimelapsePutURL:  storageSrv.URL + "/timelapse",
				TimelapseBlobKey: "previews/tl-rep-123.mp4",
			})
		case "/daemon/v1/replays/" + replay.ID:
			commitCalled.Store(true)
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
	}, fakeOBS{}, lib, nil, nil)

	if err := d.syncSingleReplay(context.Background(), replay); err == nil {
		t.Fatal("expected error when direct PUT fails")
	}
	if commitCalled.Load() {
		t.Fatal("must not commit replay metadata after direct PUT failure")
	}
}

func TestSyncSingleReplayMultipartFallback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		presignStatus int
		presignBody   string
	}{
		{"direct_upload_false", http.StatusOK, `{"direct_upload":false}`},
		{"presign_404", http.StatusNotFound, "not found"},
		{"presign_405", http.StatusMethodNotAllowed, "method not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replay, lib, thumbData, tlData := newTestReplayAndLib(t, true, true)

			var (
				gotMeta  cloudstore.ReplayMeta
				gotThumb []byte
				gotTL    []byte
				uploaded bool
			)
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/daemon/v1/replays/" + replay.ID + "/presign":
					w.WriteHeader(tc.presignStatus)
					_, _ = io.WriteString(w, tc.presignBody)
				case "/daemon/v1/replays/" + replay.ID:
					uploaded = true
					if got := r.Header.Get("Authorization"); got != "Bearer cab-secret" {
						t.Errorf("multipart Authorization = %q, want Bearer cab-secret", got)
					}
					ct := r.Header.Get("Content-Type")
					if !strings.HasPrefix(ct, "multipart/form-data;") {
						t.Errorf("expected multipart/form-data, got %q", ct)
					}
					if err := r.ParseMultipartForm(10 << 20); err != nil {
						t.Errorf("ParseMultipartForm: %v", err)
						return
					}
					if err := json.Unmarshal([]byte(r.FormValue("meta")), &gotMeta); err != nil {
						t.Errorf("unmarshal meta: %v", err)
					}
					if f, _, err := r.FormFile("thumb"); err == nil {
						gotThumb, _ = io.ReadAll(f)
						_ = f.Close()
					}
					if f, _, err := r.FormFile("timelapse"); err == nil {
						gotTL, _ = io.ReadAll(f)
						_ = f.Close()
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
			}, fakeOBS{}, lib, nil, nil)

			if err := d.syncSingleReplay(context.Background(), replay); err != nil {
				t.Fatalf("syncSingleReplay: %v", err)
			}
			if !uploaded {
				t.Fatal("expected multipart fallback upload")
			}
			if gotMeta.ID != replay.ID || gotMeta.Filename != replay.Filename {
				t.Fatalf("meta mismatch: got %+v", gotMeta)
			}
			if !bytes.Equal(gotThumb, thumbData) {
				t.Fatalf("thumb bytes = %q, want %q", gotThumb, thumbData)
			}
			if !bytes.Equal(gotTL, tlData) {
				t.Fatalf("timelapse bytes = %q, want %q", gotTL, tlData)
			}
		})
	}
}

func TestSyncSingleReplayPresignAuthOrServerError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			replay, lib, _, _ := newTestReplayAndLib(t, true, false)

			var fallbackCalled atomic.Bool
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/daemon/v1/replays/" + replay.ID + "/presign":
					http.Error(w, "nope", status)
				case "/daemon/v1/replays/" + replay.ID:
					fallbackCalled.Store(true)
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
			}, fakeOBS{}, lib, nil, nil)

			if err := d.syncSingleReplay(context.Background(), replay); err == nil {
				t.Fatalf("expected error for presign HTTP %d", status)
			}
			if fallbackCalled.Load() {
				t.Fatalf("must not fall back to multipart on presign HTTP %d", status)
			}
		})
	}
}

func TestSyncSingleReplayWithProgressAndReportCommand(t *testing.T) {
	replay, lib, _, _ := newTestReplayAndLib(t, true, true)

	var (
		mu      sync.Mutex
		details []string
		cmdBody map[string]any
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/replays/" + replay.ID + "/presign":
			_ = json.NewEncoder(w).Encode(map[string]any{"direct_upload": false})
		case "/daemon/v1/replays/" + replay.ID:
			w.WriteHeader(http.StatusOK)
		case "/daemon/v1/commands/cmd-1/result":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			cmdBody = body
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
	}, fakeOBS{}, lib, nil, nil)

	if err := d.syncSingleReplayWithProgress(context.Background(), replay, func(msg string) {
		mu.Lock()
		details = append(details, msg)
		mu.Unlock()
	}); err != nil {
		t.Fatalf("syncSingleReplayWithProgress: %v", err)
	}
	wantStages := []string{
		"Generating thumbnail…",
		"Generating 5-min time-lapse preview…",
		"Uploading preview to cloud…",
	}
	if len(details) != len(wantStages) {
		t.Fatalf("progress stages = %v, want %v", details, wantStages)
	}
	for i, want := range wantStages {
		if details[i] != want {
			t.Fatalf("stage %d = %q, want %q", i, details[i], want)
		}
	}

	if err := d.reportCommand(context.Background(), "cmd-1", cloudstore.CommandRunning, "Triggering OBS SaveReplayBuffer…", "", ""); err != nil {
		t.Fatalf("reportCommand: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if cmdBody["status"] != "running" || cmdBody["status_detail"] != "Triggering OBS SaveReplayBuffer…" {
		t.Fatalf("reportCommand payload = %+v, want status=running and status_detail", cmdBody)
	}
}
