package cloudserver

import (
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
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
	e.cab.TunnelEnabled = true
	if err := e.store.UpsertCab(t.Context(), e.cab); err != nil {
		t.Fatal(err)
	}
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
	// The daemon polls every 10s after a refused heartbeat, so this waits for the second one.
	eventually(t, "heartbeats with a bad token", func() bool { return e.heartbeats.Load() >= 2 })
	// It only dials once an accepted heartbeat says the tunnel is on.
	if e.connected() || e.handshakes.Load() != start {
		t.Fatalf("connected=%v handshakes=%d", e.connected(), e.handshakes.Load()-start)
	}
}

// A bare client ignores the heartbeat, so only the server's recheck can drop it.
func TestTunnelDroppedWhenSwitchedOffElsewhere(t *testing.T) {
	e := newTunnelEnv(t)
	client := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL: e.serve(t), Token: e.cabToken, Logger: slog.New(slog.DiscardHandler),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); client.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "tunnel", e.connected)

	before := e.handshakes.Load()
	e.cab.TunnelEnabled = false
	if err := e.store.UpsertCab(t.Context(), e.cab); err != nil {
		t.Fatal(err)
	}
	eventually(t, "drop", func() bool { return !e.connected() })
	eventually(t, "refused reconnect", func() bool { return e.handshakes.Load() > before })
	time.Sleep(100 * time.Millisecond)
	if e.connected() {
		t.Fatal("switched-off cab reconnected")
	}
}

func TestTunnelSwitch(t *testing.T) {
	e := newTunnelEnv(t)
	e.srv.cfg.TunnelRecheck = time.Hour // the admin action itself must drop the tunnel
	path := "/api/arcades/club-piu/admin/cabs/piu-1"
	e.cab.TunnelEnabled = false
	if err := e.store.UpsertCab(t.Context(), e.cab); err != nil {
		t.Fatal(err)
	}
	if err := e.store.AddSuperAdmin(t.Context(), "sub-super"); err != nil {
		t.Fatal(err)
	}
	superCl, _ := loginClient(t, e.ts.URL, "super", "return_to=/admin")
	set := func(cl *http.Client, payload map[string]any, want int) {
		t.Helper()
		if code, out := e.putJSON(t, cl, path, payload); code != want {
			t.Fatalf("update %v = %d %v, want %d", payload, code, out, want)
		}
	}

	// Off: the daemon does not dial, and the server refuses a daemon that does.
	url := e.serve(t)
	startDaemon(t, url, e.cabToken)
	e.awaitHeartbeats(t, "while off")
	if n := e.handshakes.Load(); n != 0 || e.connected() {
		t.Fatalf("switched off: handshakes=%d connected=%v", n, e.connected())
	}
	req, _ := http.NewRequest(http.MethodGet, url+tunnel.Path, nil)
	req.Header.Set("Authorization", "Bearer "+e.cabToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("handshake while off = %d, want 403", resp.StatusCode)
	}

	// An arcade owner cannot turn it on, and a refused update changes nothing.
	set(e.ownerCl, map[string]any{"name": "Renamed", "tunnel_enabled": true}, http.StatusForbidden)
	if cab, err := e.store.GetCab(t.Context(), e.cab.ID); err != nil || cab.TunnelEnabled || cab.Name != e.cab.Name {
		t.Fatalf("cab after refused update = (%+v, %v)", cab, err)
	}

	set(superCl, map[string]any{"tunnel_enabled": true}, http.StatusOK)
	eventually(t, "tunnel after switching on", e.connected)

	// Unrelated edits by the owner leave the switch and the connection alone.
	before := e.handshakes.Load()
	set(e.ownerCl, map[string]any{"name": "Renamed"}, http.StatusOK)
	e.awaitHeartbeats(t, "after a rename")
	if !e.connected() || e.handshakes.Load() != before {
		t.Fatal("renaming the cab disturbed its tunnel")
	}

	set(superCl, map[string]any{"tunnel_enabled": false}, http.StatusOK)
	eventually(t, "drop after switching off", func() bool { return !e.connected() })
	e.awaitHeartbeats(t, "after switching off")
	settled := e.handshakes.Load()
	e.awaitHeartbeats(t, "while off again")
	if e.connected() || e.handshakes.Load() != settled {
		t.Fatal("daemon kept dialing after the tunnel was switched off")
	}

	set(superCl, map[string]any{"tunnel_enabled": true}, http.StatusOK)
	eventually(t, "tunnel after switching on again", e.connected)
}

// racingStore runs hook once, after GetCab has loaded a cab and before it returns, so the caller
// carries on with a stale copy.
type racingStore struct {
	cloudstore.Store
	hook atomic.Pointer[func()]
}

func (s *racingStore) GetCab(ctx context.Context, cabID string) (cloudstore.Cab, error) {
	cab, err := s.Store.GetCab(ctx, cabID)
	if hook := s.hook.Swap(nil); hook != nil {
		(*hook)()
	}
	return cab, err
}

func TestAdminSavesDoNotRestoreStaleCab(t *testing.T) {
	const path = "/api/arcades/club-piu/admin/cabs/piu-1"
	const rotatedHash = "rotated-elsewhere"
	setSwitch := func(on bool) func(*testing.T, *autoSaveTestEnv) {
		return func(t *testing.T, e *autoSaveTestEnv) {
			if err := e.store.UpdateCabSettings(t.Context(), e.cab.ID, cloudstore.CabSettings{TunnelEnabled: &on}); err != nil {
				t.Error(err)
			}
		}
	}
	rotate := func(t *testing.T, e *autoSaveTestEnv) {
		if err := e.store.SetCabTokenHash(t.Context(), e.cab.ID, rotatedHash); err != nil {
			t.Error(err)
		}
	}
	remove := func(t *testing.T, e *autoSaveTestEnv) {
		if err := e.store.DeleteCab(t.Context(), e.cab.ID); err != nil {
			t.Error(err)
		}
	}
	for _, tc := range []struct {
		name       string
		method     string
		path       string
		initial    bool
		meanwhile  func(*testing.T, *autoSaveTestEnv)
		wantStatus int
		wantTunnel bool
	}{
		{"rename while switched off", http.MethodPut, path, true, setSwitch(false), http.StatusOK, false},
		{"rename while switched on", http.MethodPut, path, false, setSwitch(true), http.StatusOK, true},
		{"rotate while switched off", http.MethodPost, path + "/rotate-token", true, setSwitch(false), http.StatusOK, false},
		{"rotate while switched on", http.MethodPost, path + "/rotate-token", false, setSwitch(true), http.StatusOK, true},
		{"rename while token rotated", http.MethodPut, path, true, rotate, http.StatusOK, true},
		{"rename while deleted", http.MethodPut, path, true, remove, http.StatusNotFound, false},
		{"rotate while deleted", http.MethodPost, path + "/rotate-token", true, remove, http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAutoSaveTestEnv(t)
			setSwitch(tc.initial)(t, e)
			racing := &racingStore{Store: e.store}
			hook := func() { tc.meanwhile(t, e) }
			racing.hook.Store(&hook)
			e.srv.store = racing

			req, _ := http.NewRequest(tc.method, e.ts.URL+tc.path, bytes.NewBufferString(`{"name":"Renamed"}`))
			resp, err := e.ownerCl.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var out struct {
				Cab      cloudstore.Cab `json:"cab"`
				CabToken string         `json:"cab_token"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
			if racing.hook.Load() != nil {
				t.Fatal("the concurrent change never ran")
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			cab, err := e.store.GetCab(t.Context(), e.cab.ID)
			if tc.wantStatus == http.StatusNotFound {
				if !errors.Is(err, cloudstore.ErrNotFound) {
					t.Fatalf("deleted cab came back: (%+v, %v)", cab, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cab.TunnelEnabled != tc.wantTunnel {
				t.Errorf("tunnel enabled = %v, want %v", cab.TunnelEnabled, tc.wantTunnel)
			}

			wantHash := e.cab.DaemonTokenHash
			if tc.method == http.MethodPost {
				wantHash = crypto.HashToken(out.CabToken)
			} else {
				if tc.name == "rename while token rotated" {
					wantHash = rotatedHash
				}
				if cab.Name != "Renamed" || out.Cab.Name != "Renamed" || out.Cab.TunnelEnabled != tc.wantTunnel {
					t.Errorf("stored name %q, response %+v", cab.Name, out.Cab)
				}
			}
			if cab.DaemonTokenHash != wantHash {
				t.Errorf("token hash = %q, want %q", cab.DaemonTokenHash, wantHash)
			}
		})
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
