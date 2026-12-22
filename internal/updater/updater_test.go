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

func TestIsValidTag(t *testing.T) {
	valid := []string{"v0.1.0", "v0.3.0", "v1.2.3-rc.1", "v2_beta"}
	for _, tag := range valid {
		if !IsValidTag(tag) {
			t.Errorf("expected IsValidTag(%q) = true", tag)
		}
	}
	invalid := []string{"", "dev", "0.1.0", "v1..2", "../v0.1.0", "v1/2", "v1.0.0 "}
	for _, tag := range invalid {
		if IsValidTag(tag) {
			t.Errorf("expected IsValidTag(%q) = false", tag)
		}
	}
}

func TestUpdateToTagUpgradeRollbackNoopAndInvalid(t *testing.T) {
	asset, err := releaseAssetName("piu-yt-agent", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}

	dir := t.TempDir()
	exePath := filepath.Join(dir, "piu-yt-agent")
	if err := os.WriteFile(exePath, []byte("bin-v0.2.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	makePayload := func(s string) ([]byte, string) {
		b := []byte(s)
		sum := sha256.Sum256(b)
		return b, hex.EncodeToString(sum[:]) + "  " + asset + "\n"
	}
	v3Bytes, v3Sum := makePayload("bin-v0.3.0")
	v2Bytes, v2Sum := makePayload("bin-v0.2.0")

	var hits int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/repos/kevinmost/piu-yt-uploader/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.3.0"})
		case "/repos/kevinmost/piu-yt-uploader/releases/tags/v0.3.0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.3.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/v3/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/v3/checksums.txt"},
				},
			})
		case "/repos/kevinmost/piu-yt-uploader/releases/tags/v0.2.0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.0",
				"assets": []map[string]any{
					{"name": asset, "browser_download_url": srv.URL + "/dl/v2/" + asset},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/v2/checksums.txt"},
				},
			})
		case "/dl/v3/" + asset:
			_, _ = w.Write(v3Bytes)
		case "/dl/v3/checksums.txt":
			_, _ = w.Write([]byte(v3Sum))
		case "/dl/v2/" + asset:
			_, _ = w.Write(v2Bytes)
		case "/dl/v2/checksums.txt":
			_, _ = w.Write([]byte(v2Sum))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := &Updater{
		Repo:           "kevinmost/piu-yt-uploader",
		CurrentVersion: "v0.2.0",
		AssetPrefix:    "piu-yt-agent",
		ExecutablePath: exePath,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	}

	// Invalid tag rejected before any HTTP call.
	for _, bad := range []string{"dev", "../bad", ""} {
		if _, err := u.UpdateToTag(context.Background(), bad); err == nil {
			t.Fatalf("expected error for invalid tag %q", bad)
		}
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits for invalid tags, got %d", hits)
	}

	// Already at target tag -> no-op, zero HTTP calls.
	noop, err := u.UpdateToTag(context.Background(), "v0.2.0")
	if err != nil || noop.Updated || hits != 0 {
		t.Fatalf("expected no-op with 0 hits, got res=%+v err=%v hits=%d", noop, err, hits)
	}

	// FetchLatestTag
	latest, err := u.FetchLatestTag(context.Background())
	if err != nil || latest != "v0.3.0" {
		t.Fatalf("FetchLatestTag = %q, %v; want v0.3.0", latest, err)
	}

	// Upgrade v0.2.0 -> v0.3.0
	up, err := u.UpdateToTag(context.Background(), "v0.3.0")
	if err != nil || !up.Updated || up.LatestVersion != "v0.3.0" {
		t.Fatalf("upgrade failed: res=%+v err=%v", up, err)
	}
	got, _ := os.ReadFile(exePath)
	if string(got) != "bin-v0.3.0" {
		t.Fatalf("upgraded binary = %q, want bin-v0.3.0", string(got))
	}

	// Rollback v0.3.0 -> v0.2.0
	u.CurrentVersion = "v0.3.0"
	rb, err := u.UpdateToTag(context.Background(), "v0.2.0")
	if err != nil || !rb.Updated || rb.LatestVersion != "v0.2.0" {
		t.Fatalf("rollback failed: res=%+v err=%v", rb, err)
	}
	got, _ = os.ReadFile(exePath)
	if string(got) != "bin-v0.2.0" {
		t.Fatalf("rolled-back binary = %q, want bin-v0.2.0", string(got))
	}
}
