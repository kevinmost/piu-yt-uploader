package tunnel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSupervisorDownloadsAndRunsWithEnvToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell fake cloudflared test")
	}

	dir := t.TempDir()
	outFile := filepath.Join(dir, "captured.txt")

	fakeBinBody := "#!/bin/sh\necho \"ARGS=$* TOKEN=$TUNNEL_TOKEN\" > \"" + outFile + "\"\nsleep 30\n"
	expectedAsset, err := releaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err.Error())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+expectedAsset {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(fakeBinBody))
	}))
	defer srv.Close()

	// Ensure PATH doesn't satisfy LookPath so EnsureBinary actually exercises download.
	t.Setenv("PATH", "/nonexistent")

	sup := &Supervisor{
		Token:           "secret-cf-token-xyz",
		BinDir:          filepath.Join(dir, "bin"),
		DownloadBaseURL: srv.URL,
		HTTPClient:      srv.Client(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sup.Run(ctx)
		close(done)
	}()

	deadline := time.Now().Add(3 * time.Second)
	var captured string
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(outFile); err == nil && len(b) > 0 {
			captured = strings.TrimSpace(string(b))
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Supervisor.Run did not exit after cancel")
	}

	if captured == "" {
		t.Fatal("fake cloudflared did not run")
	}
	if !strings.Contains(captured, "TOKEN=secret-cf-token-xyz") {
		t.Fatalf("expected TUNNEL_TOKEN in env, got: %s", captured)
	}
	if strings.Contains(captured, "ARGS=tunnel --no-autoupdate run --token") {
		t.Fatalf("token must not be passed in CLI args: %s", captured)
	}
}
