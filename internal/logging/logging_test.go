package logging

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestParseLevel(t *testing.T) {
	tests := []struct {
		in   string
		want slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"DEBUG", slog.LevelDebug},
		{"  debug  ", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"INFO", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"WARNING", slog.LevelWarn},
		{"error", slog.LevelError},
		{"ERROR", slog.LevelError},
		{"", slog.LevelInfo},
		{"unknown", slog.LevelInfo},
	}
	for _, tc := range tests {
		if got := ParseLevel(tc.in); got != tc.want {
			t.Errorf("ParseLevel(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestNewCloudLogger(t *testing.T) {
	var buf bytes.Buffer
	logger := NewCloudLogger(&buf, slog.LevelDebug)

	logger.Debug("debug event", "k", "v")
	logger.Info("info event", slog.Group("nested", slog.String("level", "inner"), slog.String("msg", "kept")))
	logger.Warn("warn event")
	logger.Error("error event")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d log lines, want 4:\n%s", len(lines), buf.String())
	}

	wantSeverities := []string{"DEBUG", "INFO", "WARNING", "ERROR"}
	wantMessages := []string{"debug event", "info event", "warn event", "error event"}

	for i, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("line %d invalid JSON: %v (%s)", i, err, line)
		}
		if _, hasLevel := entry["level"]; hasLevel {
			t.Errorf("line %d unexpectedly contains 'level' key: %v", i, entry)
		}
		if _, hasMsg := entry["msg"]; hasMsg {
			t.Errorf("line %d unexpectedly contains 'msg' key: %v", i, entry)
		}
		if got := entry["severity"]; got != wantSeverities[i] {
			t.Errorf("line %d severity = %v, want %q", i, got, wantSeverities[i])
		}
		if got := entry["message"]; got != wantMessages[i] {
			t.Errorf("line %d message = %v, want %q", i, got, wantMessages[i])
		}
		if i == 1 {
			nested, ok := entry["nested"].(map[string]any)
			if !ok {
				t.Fatalf("line 1 missing nested group: %v", entry)
			}
			if nested["level"] != "inner" || nested["msg"] != "kept" {
				t.Errorf("nested group keys altered: %v", nested)
			}
		}
	}
}

func TestRollingWriterRotationAndBackups(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "logs")
	logPath := filepath.Join(dir, "daemon.log")

	const maxBytes = 100
	const maxBackups = 3

	rw, err := NewRollingWriter(logPath, maxBytes, maxBackups)
	if err != nil {
		t.Fatalf("NewRollingWriter: %v", err)
	}

	// Each line is 40 bytes; every 3rd write (120 > 100) triggers a rotation.
	// 15 writes -> 7 rotations, exercising backup eviction beyond maxBackups.
	for i := 0; i < 15; i++ {
		line := fmt.Sprintf("line-%02d-%s\n", i, strings.Repeat("x", 31))
		if len(line) != 40 {
			t.Fatalf("unexpected test line len %d", len(line))
		}
		if _, err := rw.Write([]byte(line)); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Active log and .1, .2, .3 must exist and be <= maxBytes.
	for _, path := range []string{logPath, logPath + ".1", logPath + ".2", logPath + ".3"} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("expected file %q to exist: %v", path, err)
		}
		if info.Size() == 0 || info.Size() > maxBytes {
			t.Errorf("file %q size = %d, want (0, %d]", path, info.Size(), maxBytes)
		}
	}
	// .4 must NOT exist (capped at maxBackups = 3).
	if _, err := os.Stat(logPath + ".4"); !os.IsNotExist(err) {
		t.Errorf("expected %q not to exist, got err=%v", logPath+".4", err)
	}

	// Latest entry should be in the active log file.
	activeData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile active: %v", err)
	}
	if !strings.Contains(string(activeData), "line-14-") {
		t.Errorf("active log missing latest write: %q", string(activeData))
	}
}

func TestRollingWriterConcurrent(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "concurrent.log")
	rw, err := NewRollingWriter(logPath, 256, 3)
	if err != nil {
		t.Fatalf("NewRollingWriter: %v", err)
	}
	defer rw.Close()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				msg := fmt.Sprintf("goroutine=%d iter=%d payload=abcdef\n", id, i)
				if _, err := rw.Write([]byte(msg)); err != nil {
					t.Errorf("Write failed: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestNewDaemonLogger(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "sub", "daemon.log")
	logger, closer, err := NewDaemonLogger(logPath, slog.LevelDebug)
	if err != nil {
		t.Fatalf("NewDaemonLogger: %v", err)
	}
	logger.Info("daemon booted", "version", "test-1.0")
	if err := closer.Close(); err != nil {
		t.Fatalf("closer.Close: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "daemon booted") || !strings.Contains(content, "version=test-1.0") {
		t.Errorf("log file missing expected output: %q", content)
	}

	// Disabled file logging ("") should still succeed with non-nil closer.
	stdoutLogger, noopCloser, err := NewDaemonLogger("", slog.LevelInfo)
	if err != nil {
		t.Fatalf("NewDaemonLogger empty path: %v", err)
	}
	if stdoutLogger == nil || noopCloser == nil {
		t.Fatalf("expected non-nil logger and closer")
	}
	if err := noopCloser.Close(); err != nil {
		t.Fatalf("noopCloser.Close: %v", err)
	}
}

func TestHTTPMiddlewareStatusLevelsAndFields(t *testing.T) {
	var buf bytes.Buffer
	logger := NewCloudLogger(&buf, slog.LevelDebug)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello world"))
	})
	mux.HandleFunc("/not-found", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	})
	mux.HandleFunc("/boom", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "fail", http.StatusInternalServerError)
	})

	handler := HTTPMiddleware(logger, mux)

	cases := []struct {
		path         string
		xff          string
		wantStatus   int
		wantSeverity string
		wantIP       string
		wantBytes    int64
	}{
		{"/healthz", "203.0.113.10, 10.0.0.1", http.StatusOK, "DEBUG", "203.0.113.10", 2},
		{"/ok", "", http.StatusOK, "INFO", "192.0.2.5", 11},
		{"/not-found", "", http.StatusNotFound, "WARNING", "192.0.2.5", 5},
		{"/boom", "", http.StatusInternalServerError, "ERROR", "192.0.2.5", 5},
	}

	for _, tc := range cases {
		buf.Reset()
		req := httptest.NewRequest(http.MethodGet, tc.path+"?secret=do-not-log", nil)
		req.RemoteAddr = "192.0.2.5:12345"
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != tc.wantStatus {
			t.Fatalf("path %s: status = %d, want %d", tc.path, rec.Code, tc.wantStatus)
		}

		var entry map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
			t.Fatalf("path %s: invalid JSON %q: %v", tc.path, buf.String(), err)
		}
		if entry["severity"] != tc.wantSeverity {
			t.Errorf("path %s: severity = %v, want %q", tc.path, entry["severity"], tc.wantSeverity)
		}
		if entry["method"] != http.MethodGet {
			t.Errorf("path %s: method = %v, want GET", tc.path, entry["method"])
		}
		if entry["path"] != tc.path {
			t.Errorf("path %s: path = %v, want %q (must omit query string)", tc.path, entry["path"], tc.path)
		}
		if int(entry["status"].(float64)) != tc.wantStatus {
			t.Errorf("path %s: logged status = %v, want %d", tc.path, entry["status"], tc.wantStatus)
		}
		if int64(entry["bytes"].(float64)) != tc.wantBytes {
			t.Errorf("path %s: logged bytes = %v, want %d", tc.path, entry["bytes"], tc.wantBytes)
		}
		if entry["client_ip"] != tc.wantIP {
			t.Errorf("path %s: client_ip = %v, want %q", tc.path, entry["client_ip"], tc.wantIP)
		}
		if _, ok := entry["duration_ms"]; !ok {
			t.Errorf("path %s: missing duration_ms field", tc.path)
		}
	}
}

func TestHTTPMiddlewarePanicRecovery(t *testing.T) {
	var buf bytes.Buffer
	logger := NewCloudLogger(&buf, slog.LevelInfo)

	handler := HTTPMiddleware(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("kaboom")
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/test", nil)
	req.RemoteAddr = "198.51.100.7:5555"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "internal server error") {
		t.Errorf("body = %q, want internal server error message", rec.Body.String())
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 panic log entry, got %d:\n%s", len(lines), buf.String())
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if entry["severity"] != "ERROR" {
		t.Errorf("severity = %v, want ERROR", entry["severity"])
	}
	if entry["panic"] != "kaboom" {
		t.Errorf("panic = %v, want kaboom", entry["panic"])
	}
	stack, _ := entry["stack"].(string)
	if !strings.Contains(stack, "TestHTTPMiddlewarePanicRecovery") {
		t.Errorf("stack trace missing caller frame: %q", stack)
	}
}

type nonFlusherWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (n *nonFlusherWriter) Header() http.Header         { return n.header }
func (n *nonFlusherWriter) WriteHeader(statusCode int)  { n.code = statusCode }
func (n *nonFlusherWriter) Write(p []byte) (int, error) { return n.body.Write(p) }

func TestHTTPMiddlewarePreservesFlusher(t *testing.T) {
	var buf bytes.Buffer
	logger := NewCloudLogger(&buf, slog.LevelInfo)

	var sawFlusher bool
	handler := HTTPMiddleware(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		sawFlusher = ok
		if ok {
			fl.Flush()
		}
		_, _ = w.Write([]byte("stream"))
	}))

	// httptest.ResponseRecorder implements http.Flusher.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if !sawFlusher {
		t.Errorf("expected wrapped ResponseRecorder to implement http.Flusher")
	}
	if !rec.Flushed {
		t.Errorf("expected underlying ResponseRecorder.Flush to be called")
	}

	// A ResponseWriter without http.Flusher should not falsely advertise it.
	nf := &nonFlusherWriter{header: make(http.Header)}
	handler.ServeHTTP(nf, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if sawFlusher {
		t.Errorf("expected wrapped non-Flusher writer not to implement http.Flusher")
	}
}
