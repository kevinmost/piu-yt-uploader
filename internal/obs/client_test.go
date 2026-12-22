package obs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestOBSClientReadOnlyDiscoveryAndButtonEvent(t *testing.T) {
	const (
		password  = "super-secret-obs"
		salt      = "test-salt-123"
		challenge = "test-challenge-456"
		recordDir = `C:\Users\arcade\Videos`
		savedPath = `C:\Users\arcade\Videos\Replay 2026-12-22 15-00-00.mkv`
	)
	expectedAuth := computeOBSAuth(password, salt, challenge)

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// 1. Send Hello with auth challenge.
		_ = conn.WriteJSON(map[string]any{
			"op": opHello,
			"d": map[string]any{
				"obsWebSocketVersion": "5.5.0",
				"rpcVersion":          1,
				"authentication": map[string]any{
					"challenge": challenge,
					"salt":      salt,
				},
			},
		})

		// 2. Read Identify and verify auth string.
		var env wsEnvelope
		if err := conn.ReadJSON(&env); err != nil || env.Op != opIdentify {
			return
		}
		var ident identifyData
		_ = json.Unmarshal(env.D, &ident)
		if ident.Authentication != expectedAuth {
			_ = conn.Close()
			return
		}

		// 3. Send Identified.
		_ = conn.WriteJSON(map[string]any{
			"op": opIdentified,
			"d":  map[string]any{"negotiatedRpcVersion": 1},
		})

		for {
			var msg wsEnvelope
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if msg.Op != opRequest {
				continue
			}
			var req requestData
			_ = json.Unmarshal(msg.D, &req)

			switch req.RequestType {
			case "GetReplayBufferStatus":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": true},
					},
				})
			case "GetRecordDirectory":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"recordDirectory": recordDir},
					},
				})
				// Simulate physical wired button pressing Save Replay.
				_ = conn.WriteJSON(map[string]any{
					"op": opEvent,
					"d": map[string]any{
						"eventType": "ReplayBufferSaved",
						"eventData": map[string]any{"savedReplayPath": savedPath},
					},
				})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var gotDir, gotSaved string

	client := NewClient(wsURL, password, nil)
	client.OnRecordDirectory(func(dir string) {
		mu.Lock()
		gotDir = dir
		mu.Unlock()
	})
	client.OnReplaySaved(func(path string) {
		mu.Lock()
		gotSaved = path
		mu.Unlock()
	})
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := gotDir == recordDir && gotSaved == savedPath
		mu.Unlock()
		if done && client.Status().ReplayBufferActive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	st := client.Status()
	if !st.Connected || !st.ReplayBufferActive || st.RecordDirectory != recordDir {
		t.Fatalf("unexpected OBS status: %+v", st)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotDir != recordDir {
		t.Fatalf("OnRecordDirectory = %q, want %q", gotDir, recordDir)
	}
	if gotSaved != savedPath {
		t.Fatalf("OnReplaySaved = %q, want %q", gotSaved, savedPath)
	}
}
