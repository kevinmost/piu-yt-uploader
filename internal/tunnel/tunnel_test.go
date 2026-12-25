package tunnel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	testCab   = "cab-1"
	testToken = "secret-cab-token"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type testServer struct {
	*httptest.Server
	hub      *Hub
	attempts atomic.Int64
	status   atomic.Int64 // when non-zero, refuse handshakes with this status
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	s := &testServer{hub: NewHub(HubConfig{Logger: quiet, PingInterval: 100 * time.Millisecond, PingTimeout: 2 * time.Second})}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+Path, func(w http.ResponseWriter, r *http.Request) {
		s.attempts.Add(1)
		if code := s.status.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var up websocket.Upgrader
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		session, err := s.hub.Attach(testCab, ws)
		if err != nil {
			return
		}
		<-session.Done()
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(func() {
		s.hub.Close()
		s.Server.Close()
	})
	return s
}

func testClientConfig(url, dir string) ClientConfig {
	return ClientConfig{
		ServerURL: url, Token: testToken, Logger: quiet,
		Roots: map[string]Root{
			RootClips: {Dir: func() string { return dir }},
			RootDVR: {
				Dir:   func() string { return dir },
				Allow: func(name string) bool { return strings.HasSuffix(name, ".mkv") },
			},
		},
		BackoffMin: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
		PingInterval: 100 * time.Millisecond, PingTimeout: 2 * time.Second,
	}
}

// startClient runs a client and returns a function that stops it and waits for Run to return.
func startClient(t *testing.T, cfg ClientConfig) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewClient(cfg).Run(ctx)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("client did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func connect(t *testing.T) (*testServer, string) {
	t.Helper()
	s, dir := newTestServer(t), t.TempDir()
	startClient(t, testClientConfig(s.URL, dir))
	waitFor(t, "connection", func() bool { return s.hub.Connected(testCab) })
	return s, dir
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)
	return b
}

func writeFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// sparseFile creates a large file cheaply, with data written at offset.
func sparseFile(t *testing.T, dir, name string, size, offset int64, data []byte) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(data, offset); err != nil {
		t.Fatal(err)
	}
}

func TestFileRanges(t *testing.T) {
	s, dir := connect(t)
	data := randomBytes(300_000)
	writeFile(t, dir, "a b#%.mp4", data)
	writeFile(t, dir, "empty.mp4", nil)

	for _, tc := range []struct {
		name           string
		file           string
		offset, length int64
		want           []byte
		err            error
	}{
		{"whole", "a b#%.mp4", 0, 0, data, nil},
		{"prefix", "a b#%.mp4", 0, 10, data[:10], nil},
		{"middle", "a b#%.mp4", 70_000, 100_001, data[70_000:170_001], nil},
		{"open ended", "a b#%.mp4", 299_000, 0, data[299_000:], nil},
		{"last byte", "a b#%.mp4", 299_999, 1, data[299_999:], nil},
		{"past end is shortened", "a b#%.mp4", 299_990, 500, data[299_990:], nil},
		{"huge length", "a b#%.mp4", 5, 1<<63 - 1, data[5:], nil},
		{"offset at end", "a b#%.mp4", 300_000, 0, nil, ErrRangeNotSatisfiable},
		{"negative offset", "a b#%.mp4", -1, 0, nil, ErrRangeNotSatisfiable},
		{"empty", "empty.mp4", 0, 0, []byte{}, nil},
		{"empty with length", "empty.mp4", 0, 10, []byte{}, nil},
		{"empty with offset", "empty.mp4", 1, 0, nil, ErrRangeNotSatisfiable},
		{"missing", "nope.mp4", 0, 0, nil, ErrFileNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := s.hub.OpenFile(t.Context(), testCab, RootClips, tc.file, tc.offset, tc.length)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("read %d bytes (err %v), want %d matching bytes", len(got), err, len(tc.want))
			}
			size := int64(len(data))
			if strings.HasPrefix(tc.file, "empty") {
				size = 0
			}
			if f.Length != int64(len(tc.want)) || f.Size != size || f.Offset != tc.offset || f.ETag == "" || f.ModTime.IsZero() {
				t.Fatalf("metadata = %+v", f)
			}
		})
	}

	if _, err := s.hub.OpenFile(t.Context(), "other-cab", RootClips, "empty.mp4", 0, 0); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("unknown cab err = %v", err)
	}
}

func TestLargeFileStreamsWithoutBuffering(t *testing.T) {
	s, dir := connect(t)
	const size, at = int64(300 << 20), int64(210 << 20)
	data := randomBytes(8 << 20)
	sparseFile(t, dir, "big.mkv", size, at, data)

	f, err := s.hub.OpenFile(t.Context(), testCab, RootDVR, "big.mkv", at, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || !bytes.Equal(got, data) || f.Size != size {
		t.Fatalf("range past 200 MiB: %d bytes, size %d, err %v", len(got), f.Size, err)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f, err = s.hub.OpenFile(t.Context(), testCab, RootDVR, "big.mkv", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n, err := io.Copy(io.Discard, f)
	runtime.ReadMemStats(&after)
	if n != size || err != nil {
		t.Fatalf("copied %d, err %v", n, err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > uint64(size/3) {
		t.Fatalf("allocated %d MiB while streaming %d MiB", alloc>>20, size>>20)
	}
}

func TestConcurrentTransfers(t *testing.T) {
	s, dir := connect(t)
	data := randomBytes(3 << 20)
	writeFile(t, dir, "c.mp4", data)
	sparseFile(t, dir, "stalled.mkv", 64<<20, 0, []byte("x"))

	// Neither an unread transfer nor a canceled one may affect the others.
	stalled, err := s.hub.OpenFile(t.Context(), testCab, RootDVR, "stalled.mkv", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	ctx, cancel := context.WithCancel(t.Context())
	canceled, err := s.hub.OpenFile(ctx, testCab, RootDVR, "stalled.mkv", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer canceled.Close()

	var wg sync.WaitGroup
	for i := range 80 { // more than maxConcurrentRequests, so some must queue
		wg.Go(func() {
			off := int64(i * 1000)
			f, err := s.hub.OpenFile(t.Context(), testCab, RootClips, "c.mp4", off, 1<<20)
			if err != nil {
				t.Errorf("transfer %d: %v", i, err)
				return
			}
			defer f.Close()
			h := sha256.New()
			if _, err := io.Copy(h, f); err != nil {
				t.Errorf("transfer %d: %v", i, err)
				return
			}
			if want := sha256.Sum256(data[off : off+1<<20]); !bytes.Equal(h.Sum(nil), want[:]) {
				t.Errorf("transfer %d: hash mismatch", i)
			}
		})
	}
	cancel()
	if _, err := io.Copy(io.Discard, canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled transfer err = %v", err)
	}
	wg.Wait()
	if s.attempts.Load() != 1 {
		t.Fatalf("connection was re-established: %d attempts", s.attempts.Load())
	}
}

func TestInterruptedTransferReturnsError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt func(s *testServer, dir string, stopClient func()) error
	}{
		{"network drop", func(s *testServer, _ string, _ func()) error {
			return s.hub.session(testCab).conn.ws.NetConn().Close()
		}},
		{"daemon exits", func(_ *testServer, _ string, stop func()) error { stop(); return nil }},
		{"file truncated", func(_ *testServer, dir string, _ func()) error {
			return os.Truncate(filepath.Join(dir, "big.mkv"), 1<<20)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := newTestServer(t), t.TempDir()
			sparseFile(t, dir, "big.mkv", 128<<20, 0, []byte("x"))
			stop := startClient(t, testClientConfig(s.URL, dir))
			waitFor(t, "connection", func() bool { return s.hub.Connected(testCab) })
			f, err := s.hub.OpenFile(t.Context(), testCab, RootDVR, "big.mkv", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := io.ReadFull(f, make([]byte, 1000)); err != nil {
				t.Fatal(err)
			}
			if err := tc.interrupt(s, dir, stop); err != nil {
				t.Fatal(err)
			}
			if n, err := io.Copy(io.Discard, f); err == nil {
				t.Fatalf("short transfer of %d bytes reported success", n)
			}
		})
	}
}

func TestRejectsUnsafeNames(t *testing.T) {
	s, dir := connect(t)
	outside := filepath.Join(t.TempDir(), "outside.mkv")
	if err := os.WriteFile(outside, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "ok.mkv", []byte("ok"))
	writeFile(t, dir, ".hidden.mkv", []byte("x"))
	writeFile(t, dir, "notes.txt", []byte("x"))
	if err := os.Mkdir(filepath.Join(dir, "sub.mkv"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "sub.mkv"), "in.mkv", []byte("x"))
	if err := os.Symlink(outside, filepath.Join(dir, "link.mkv")); err != nil {
		t.Logf("symlinks unavailable: %v", err)
	}

	if f, err := s.hub.OpenFile(t.Context(), testCab, RootDVR, "ok.mkv", 0, 0); err != nil {
		t.Fatalf("control file: %v", err)
	} else {
		_ = f.Close()
	}

	names := []string{"", ".", "..", ".hidden.mkv", "notes.txt", "link.mkv", "sub.mkv", "sub.mkv/in.mkv",
		"../outside.mkv", `..\outside.mkv`, outside, "ok.mkv:stream.mkv", `C:\x.mkv`, "ok.mkv\x00.mkv"}
	handler := filesHandler(testClientConfig("", dir).Roots)
	for _, name := range names {
		if _, err := s.hub.OpenFile(t.Context(), testCab, RootDVR, name, 0, 0); !errors.Is(err, ErrFileNotFound) {
			t.Errorf("hub OpenFile(%q) err = %v", name, err)
		}
		// The daemon must refuse these on its own, without relying on hub checks.
		var escaped strings.Builder
		for _, b := range []byte(name) {
			fmt.Fprintf(&escaped, "%%%02X", b)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/dvr/"+escaped.String(), nil))
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), dir) {
			t.Errorf("daemon served %q: %d %s", name, rec.Code, rec.Body)
		}
	}
	if _, err := s.hub.OpenFile(t.Context(), testCab, "secrets", "ok.mkv", 0, 0); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("unknown root err = %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/files/dvr/ok.mkv", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d", rec.Code)
	}
}

func TestReconnectsAfterDrop(t *testing.T) {
	s, dir := connect(t)
	writeFile(t, dir, "a.mp4", []byte("hello"))
	for range 3 {
		old := s.hub.session(testCab)
		_ = old.conn.ws.NetConn().Close()
		waitFor(t, "reconnect", func() bool { cur := s.hub.session(testCab); return cur != nil && cur != old })
	}
	f, err := s.hub.OpenFile(t.Context(), testCab, RootClips, "a.mp4", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := io.ReadAll(f); string(got) != "hello" || err != nil {
		t.Fatalf("after reconnect: %q, %v", got, err)
	}
}

func TestBadTokenRetriesSlowlyThenRecovers(t *testing.T) {
	s := newTestServer(t)
	s.status.Store(http.StatusUnauthorized)
	cfg := testClientConfig(s.URL, t.TempDir())
	var logs syncBuffer
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	cfg.BackoffMin, cfg.BackoffMax = time.Millisecond, 400*time.Millisecond
	startClient(t, cfg)

	waitFor(t, "first attempt", func() bool { return s.attempts.Load() == 1 })
	time.Sleep(150 * time.Millisecond) // the shortest allowed wait is 200ms
	if n := s.attempts.Load(); n != 1 {
		t.Fatalf("%d attempts; rejected token was retried quickly", n)
	}
	if s.hub.Connected(testCab) {
		t.Fatal("rejected cab is registered")
	}
	waitFor(t, "another attempt", func() bool { return s.attempts.Load() >= 2 })
	s.status.Store(0)
	waitFor(t, "recovery", func() bool { return s.hub.Connected(testCab) })
	if out := logs.String(); !strings.Contains(out, "rejected the cab token") || strings.Contains(out, testToken) {
		t.Fatalf("logs: %s", out)
	}
}

func TestShortConnectionsKeepBackingOff(t *testing.T) {
	s := newTestServer(t)
	cfg := testClientConfig(s.URL, t.TempDir())
	cfg.BackoffMin, cfg.BackoffMax, cfg.StableAfter = 20*time.Millisecond, 5*time.Second, time.Minute
	startClient(t, cfg)
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		s.hub.Disconnect(testCab)
		time.Sleep(time.Millisecond)
	}
	// Minimum waits are 10, 20, 40, ... 640, so at most 8 attempts fit in 1.5s.
	if n := s.attempts.Load(); n < 2 || n > 8 {
		t.Fatalf("%d attempts in 1.5s", n)
	}
}

func TestNewerConnectionReplacesOlder(t *testing.T) {
	s := newTestServer(t)
	endpoint, err := tunnelURL(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Single attempts, so a reconnect cannot hide the new session being unregistered.
	dial := func(dir string) {
		go func() { _, _ = NewClient(testClientConfig(s.URL, dir)).connectOnce(t.Context(), endpoint) }()
	}
	dial(t.TempDir())
	waitFor(t, "first connection", func() bool { return s.hub.Connected(testCab) })
	old := s.hub.session(testCab)

	dir := t.TempDir()
	writeFile(t, dir, "second.mp4", []byte("2"))
	dial(dir)
	select {
	case <-old.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("old connection was not closed")
	}
	current := s.hub.session(testCab)
	if current == nil || current == old {
		t.Fatal("new connection is not registered")
	}
	time.Sleep(100 * time.Millisecond) // let the old session's cleanup run
	if s.hub.session(testCab) != current {
		t.Fatal("old session's cleanup unregistered the new connection")
	}
	f, err := s.hub.OpenFile(t.Context(), testCab, RootClips, "second.mp4", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := io.ReadAll(f); string(got) != "2" || err != nil {
		t.Fatalf("read through new connection: %q, %v", got, err)
	}
}

// freezableProxy forwards TCP until frozen, then keeps sockets open but moves no data.
func freezableProxy(t *testing.T, target string) (addr string, frozen *atomic.Bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	frozen = new(atomic.Bool)
	var mu sync.Mutex
	var conns []net.Conn
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if frozen.Load() {
				return
			}
			if n > 0 {
				_, _ = dst.Write(buf[:n])
			}
			if err != nil {
				_ = dst.Close()
				return
			}
		}
	}
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				_ = in.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, in, out)
			mu.Unlock()
			go pipe(in, out)
			go pipe(out, in)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return ln.Addr().String(), frozen
}

func TestHalfOpenConnectionIsDetected(t *testing.T) {
	s := newTestServer(t)
	addr, frozen := freezableProxy(t, s.Listener.Addr().String())
	cfg := testClientConfig("http://"+addr, t.TempDir())
	cfg.PingTimeout, cfg.HandshakeTimeout = 300*time.Millisecond, 500*time.Millisecond
	s.hub.cfg.PingTimeout = 300 * time.Millisecond

	ended := make(chan struct{})
	endpoint, err := tunnelURL(cfg.ServerURL)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(ended)
		_, _ = NewClient(cfg).connectOnce(t.Context(), endpoint)
	}()
	waitFor(t, "connection", func() bool { return s.hub.Connected(testCab) })
	time.Sleep(600 * time.Millisecond) // idle, but healthy
	if !s.hub.Connected(testCab) {
		t.Fatal("healthy idle connection was dropped")
	}
	frozen.Store(true)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not notice the dead connection")
	}
	waitFor(t, "hub to notice", func() bool { return !s.hub.Connected(testCab) })
}

func TestTunnelURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://cab.example/":     "wss://cab.example/daemon/v1/tunnel",
		"http://localhost:8080":    "ws://localhost:8080/daemon/v1/tunnel",
		"https://cab.example/base": "wss://cab.example/base/daemon/v1/tunnel",
		"ftp://cab.example":        "",
		"":                         "",
		"https://":                 "",
	} {
		got, err := tunnelURL(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("tunnelURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
