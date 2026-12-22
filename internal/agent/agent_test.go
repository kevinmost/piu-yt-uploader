package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/obs"
)

type fakeOBS struct{}

func (fakeOBS) Status() obs.Status { return obs.Status{Connected: true, ReplayBufferActive: true} }
func (fakeOBS) SaveReplayBuffer(_ context.Context) (string, error) {
	return "", errors.New("unused")
}

func newHeartbeatServer(t *testing.T, desired, repo string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/heartbeat" {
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
	srv := newHeartbeatServer(t, "v0.3.0", "kevinmost/piu-yt-uploader")
	done := make(chan string, 1)
	var appliedRepo, appliedTag atomic.Value

	ag := New(Config{
		ServerURL:    srv.URL,
		CabToken:     "tok",
		AgentVersion: "v0.2.0",
		HTTPClient:   srv.Client(),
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
		if appliedRepo.Load() != "kevinmost/piu-yt-uploader" || appliedTag.Load() != "v0.3.0" {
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
		ServerURL:    srv.URL,
		CabToken:     "tok",
		AgentVersion: "v0.2.0",
		HTTPClient:   srv.Client(),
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
				ServerURL:    srv.URL,
				CabToken:     "tok",
				AgentVersion: "v0.2.0",
				HTTPClient:   srv.Client(),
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
		AgentVersion:        "v0.2.0",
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
