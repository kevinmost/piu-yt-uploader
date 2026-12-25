package cloudserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/stream-cab/internal/daemon"
	"github.com/kevinmost/stream-cab/internal/logging"
	"github.com/kevinmost/stream-cab/internal/media"
	"github.com/kevinmost/stream-cab/internal/tunnel"
)

// tunnelEnv runs the server behind the production middleware so upgrades take the real path.
type tunnelEnv struct {
	*autoSaveTestEnv
	handler    http.Handler
	heartbeats atomic.Int64 // accepted or refused
	handshakes atomic.Int64
}

func newTunnelEnv(t *testing.T) *tunnelEnv {
	t.Helper()
	e := &tunnelEnv{autoSaveTestEnv: newAutoSaveTestEnv(t)}
	e.srv.cfg.IdlePollSec = 1
	e.srv.cfg.TunnelRecheck = 50 * time.Millisecond
	inner := logging.HTTPMiddleware(slog.New(slog.DiscardHandler), e.srv)
	e.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/daemon/v1/heartbeat":
			e.heartbeats.Add(1)
		case tunnel.Path:
			e.handshakes.Add(1)
		}
		inner.ServeHTTP(w, r)
	})
	t.Cleanup(e.srv.CloseTunnels)
	return e
}

func (e *tunnelEnv) serve(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(e.handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

// startDaemon runs a real daemon whose DVR directory is returned.
func startDaemon(t *testing.T, serverURL, token string) string {
	t.Helper()
	dvrDir, data := t.TempDir(), t.TempDir()
	logger := slog.New(slog.DiscardHandler)
	dvr := media.NewDVRManager(dvrDir, 6*time.Hour, filepath.Join(data, "clips"), filepath.Join(data, "sprites"),
		filepath.Join(data, "tmp"), filepath.Join(data, "tracked.json"), "no-ffmpeg", "no-ffprobe", logger)
	d := daemon.New(daemon.Config{ServerURL: serverURL, CabToken: token, DataDir: data, Logger: logger}, nil, dvr, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return dvrDir
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (e *tunnelEnv) connected() bool { return e.srv.tunnels.Connected(e.cab.ID) }

func (e *tunnelEnv) awaitHeartbeats(t *testing.T, what string) {
	t.Helper()
	start := e.heartbeats.Load()
	eventually(t, "heartbeats "+what, func() bool { return e.heartbeats.Load() >= start+2 })
}

func TestTunnelEndToEndWithRealDaemon(t *testing.T) {
	e := newTunnelEnv(t)
	dvrDir := startDaemon(t, e.serve(t), e.cabToken)
	eventually(t, "tunnel", e.connected)

	data := bytes.Repeat([]byte("0123456789abcdef"), 4<<20) // 64 MiB
	if err := os.WriteFile(filepath.Join(dvrDir, "rec.mkv"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := e.srv.OpenCabFile(t.Context(), e.cab.ID, tunnel.RootDVR, "rec.mkv", 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, 100)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}
	e.awaitHeartbeats(t, "during a transfer")
	rest, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(append(head, rest...), data[7:]) {
		t.Fatalf("transfer: %d bytes, err %v", len(rest), err)
	}

	if err := os.WriteFile(filepath.Join(dvrDir, "private.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.OpenCabFile(t.Context(), e.cab.ID, tunnel.RootDVR, "private.txt", 0, 0); !errors.Is(err, tunnel.ErrFileNotFound) {
		t.Fatalf("non-video DVR file err = %v", err)
	}

	// The daemon reconnects by itself after the server drops it.
	before := e.handshakes.Load()
	e.srv.tunnels.Disconnect(e.cab.ID)
	eventually(t, "reconnect", func() bool { return e.handshakes.Load() > before && e.connected() })
}

func TestTunnelReconnectsAfterServerRestart(t *testing.T) {
	e := newTunnelEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	first := &http.Server{Handler: e.handler}
	go func() { _ = first.Serve(ln) }()
	startDaemon(t, "http://"+addr, e.cabToken)
	eventually(t, "tunnel", e.connected)

	_ = first.Close()
	e.srv.tunnels.Disconnect(e.cab.ID) // hijacked connections outlive http.Server.Close
	time.Sleep(200 * time.Millisecond)
	if e.connected() {
		t.Fatal("connected while the server is down")
	}

	ln, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	second := &http.Server{Handler: e.handler}
	go func() { _ = second.Serve(ln) }()
	t.Cleanup(func() { _ = second.Close() })
	eventually(t, "reconnect after restart", e.connected)
	e.awaitHeartbeats(t, "after restart")
}

func TestTunnelBadTokenKeepsHeartbeatPolling(t *testing.T) {
	e := newTunnelEnv(t)
	url := e.serve(t)
	for _, auth := range []string{"", "Bearer wrong", "Basic abc"} {
		req, _ := http.NewRequest(http.MethodGet, url+tunnel.Path, nil)
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q = %d, want 401", auth, resp.StatusCode)
		}
	}
	start := e.handshakes.Load()
	startDaemon(t, url, "wrong")
	eventually(t, "handshake", func() bool { return e.handshakes.Load() == start+1 })
	// The daemon polls every 10s after a refused heartbeat, so this waits for the second one.
	eventually(t, "heartbeats with a refused tunnel", func() bool { return e.heartbeats.Load() >= 2 })
	if e.connected() || e.handshakes.Load() != start+1 {
		t.Fatalf("connected=%v handshakes=%d", e.connected(), e.handshakes.Load()-start)
	}
}

func TestTunnelDroppedWhenTokenRevoked(t *testing.T) {
	admin := func(method, path string) func(*testing.T, *tunnelEnv) {
		return func(t *testing.T, e *tunnelEnv) {
			req, _ := http.NewRequest(method, e.ts.URL+path, bytes.NewBufferString("{}"))
			resp, err := e.ownerCl.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s %s = %d", method, path, resp.StatusCode)
			}
		}
	}
	for _, tc := range []struct {
		name    string
		recheck time.Duration
		revoke  func(*testing.T, *tunnelEnv)
	}{
		// An hour-long recheck proves the admin action itself drops the tunnel.
		{"rotate", time.Hour, admin(http.MethodPost, "/api/arcades/club-piu/admin/cabs/piu-1/rotate-token")},
		{"delete cab", time.Hour, admin(http.MethodDelete, "/api/arcades/club-piu/admin/cabs/piu-1")},
		{"delete arcade", time.Hour, admin(http.MethodDelete, "/api/platform/arcades/club-piu")},
		{"changed by another instance", 50 * time.Millisecond, func(t *testing.T, e *tunnelEnv) {
			cab := e.cab
			cab.DaemonTokenHash = "different"
			if err := e.store.UpsertCab(t.Context(), cab); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTunnelEnv(t)
			e.srv.cfg.TunnelRecheck = tc.recheck
			startDaemon(t, e.serve(t), e.cabToken)
			eventually(t, "tunnel", e.connected)
			before := e.handshakes.Load()
			tc.revoke(t, e)
			eventually(t, "drop", func() bool { return !e.connected() })
			eventually(t, "refused reconnect", func() bool { return e.handshakes.Load() > before })
			time.Sleep(100 * time.Millisecond)
			if e.connected() {
				t.Fatal("revoked token reconnected")
			}
		})
	}
}
