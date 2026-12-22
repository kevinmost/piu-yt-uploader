package youtube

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
	"strconv"
	"sync/atomic"
	"testing"
)

func TestResumableChunkedUploadWithRetry(t *testing.T) {
	data := bytes.Repeat([]byte("PIU-VIDEO-DATA!"), 20000) // ~300 KB
	videoPath := filepath.Join(t.TempDir(), "replay.mkv")
	if err := os.WriteFile(videoPath, data, 0o644); err != nil {
		t.Fatalf("write video: %v", err)
	}

	var received bytes.Buffer
	var chunk2Attempts atomic.Int32
	var gotMeta map[string]any

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/upload" {
			if r.Header.Get("Authorization") != "Bearer tok-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&gotMeta)
			w.Header().Set("Location", srv.URL+"/session/abc")
			w.WriteHeader(http.StatusOK)
			return
		}

		if r.Method == http.MethodPut && r.URL.Path == "/session/abc" {
			// Handle resume status probe ("bytes */total")
			if bytes.HasPrefix([]byte(r.Header.Get("Content-Range")), []byte("bytes */")) {
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(received.Len()-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}

			chunk, _ := io.ReadAll(r.Body)
			if received.Len() == 0 {
				received.Write(chunk)
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(received.Len()-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}

			// Simulate a transient 503 on the first attempt of chunk 2.
			if chunk2Attempts.Add(1) == 1 {
				http.Error(w, "temporary backend error", http.StatusServiceUnavailable)
				return
			}

			received.Write(chunk)
			if received.Len() < len(data) {
				w.Header().Set("Range", "bytes=0-"+strconv.Itoa(received.Len()-1))
				w.WriteHeader(http.StatusPermanentRedirect)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"yt_video_999"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	uploader := &Uploader{
		HTTPClient:    srv.Client(),
		UploadInitURL: srv.URL + "/upload",
		ChunkSize:     128 * 1024, // 128 KiB -> 3 chunks
	}

	var lastUploaded, lastTotal int64
	videoID, err := uploader.Upload(context.Background(), UploadRequest{
		AccessToken: "tok-123",
		FilePath:    videoPath,
		Title:       "PIU Replay — Test",
		Privacy:     "unlisted",
		OnProgress: func(up, total int64) {
			lastUploaded = up
			lastTotal = total
		},
	})
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if videoID != "yt_video_999" {
		t.Fatalf("videoID = %q, want yt_video_999", videoID)
	}
	if !bytes.Equal(received.Bytes(), data) {
		t.Fatalf("uploaded bytes mismatch: got %d, want %d", received.Len(), len(data))
	}
	if lastUploaded != int64(len(data)) || lastTotal != int64(len(data)) {
		t.Fatalf("progress = %d/%d, want %d/%d", lastUploaded, lastTotal, len(data), len(data))
	}

	statusObj := gotMeta["status"].(map[string]any)
	if statusObj["privacyStatus"] != "unlisted" {
		t.Fatalf("privacyStatus = %v, want unlisted", statusObj["privacyStatus"])
	}
	ppp := gotMeta["paidProductPlacementDetails"].(map[string]any)
	if ppp["hasPaidProductPlacement"] != false {
		t.Fatalf("hasPaidProductPlacement = %v, want false", ppp["hasPaidProductPlacement"])
	}
}

func TestFriendlyYouTubeErrorMapping(t *testing.T) {
	body := []byte(`{"error":{"message":"Video too long","errors":[{"reason":"videoTooLong","message":"Video too long"}]}}`)
	err := parseYouTubeError(http.StatusBadRequest, body)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatal("expected *APIError")
	}
	if apiErr.Reason != "videoTooLong" {
		t.Fatalf("Reason = %q, want videoTooLong", apiErr.Reason)
	}
	if apiErr.FriendlyMsg == "" {
		t.Fatal("expected FriendlyMsg for videoTooLong")
	}
}
