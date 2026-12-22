package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCheckAndUpdateVerifiesChecksumAndSwapsBinary(t *testing.T) {
	asset, err := releaseAssetName("piu-yt-uploader", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}

	dir := t.TempDir()
	exePath := filepath.Join(dir, "piu-yt-uploader")
	if err := os.WriteFile(exePath, []byte("old-binary-v0.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	newPayload := []byte("new-binary-v0.2.0")
	sum := sha256.Sum256(newPayload)
	checksumLine := hex.EncodeToString(sum[:]) + "  " + asset + "\n"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/kevinmost/piu-yt-uploader/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
				},
			})
		case "/dl/" + asset:
			_, _ = w.Write(newPayload)
		case "/dl/checksums.txt":
			_, _ = w.Write([]byte(checksumLine))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := &Updater{
		Repo:           "kevinmost/piu-yt-uploader",
		CurrentVersion: "v0.1.0",
		ExecutablePath: exePath,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	}

	res, err := u.CheckAndUpdate(context.Background())
	if err != nil {
		t.Fatalf("CheckAndUpdate: %v", err)
	}
	if !res.Updated || res.LatestVersion != "v0.2.0" {
		t.Fatalf("unexpected result: %+v", res)
	}

	got, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(newPayload) {
		t.Fatalf("binary content = %q, want %q", string(got), string(newPayload))
	}
}

func TestCheckAndUpdateRejectsBadChecksum(t *testing.T) {
	asset, err := releaseAssetName("piu-yt-uploader", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}

	dir := t.TempDir()
	exePath := filepath.Join(dir, "piu-yt-uploader")
	if err := os.WriteFile(exePath, []byte("orig"), 0o755); err != nil {
		t.Fatal(err)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/kevinmost/piu-yt-uploader/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
				},
			})
		case "/dl/" + asset:
			_, _ = w.Write([]byte("tampered-binary"))
		case "/dl/checksums.txt":
			_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  " + asset + "\n"))
		}
	}))
	defer srv.Close()

	u := &Updater{
		Repo:           "kevinmost/piu-yt-uploader",
		CurrentVersion: "v0.1.0",
		ExecutablePath: exePath,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	}
	if _, err := u.CheckAndUpdate(context.Background()); err == nil {
		t.Fatal("expected checksum mismatch error")
	}

	got, _ := os.ReadFile(exePath)
	if string(got) != "orig" {
		t.Fatalf("original binary was modified on checksum mismatch: %q", string(got))
	}
}
