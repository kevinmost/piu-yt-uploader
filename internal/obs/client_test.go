package obs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestOBSClientAuthAndSaveReplayBuffer(t *testing.T) {
	const (
		password  = "super-secret-obs"
		salt      = "test-salt-123"
		challenge = "test-challenge-456"
		savedPath = `C:\Users\arcade\Videos\Replay 2026-12-21 15-00-00.mkv`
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

		// Also send an unsolicited ReplayBufferSaved (e.g. physical button) — client must ignore it.
		_ = conn.WriteJSON(map[string]any{
			"op": opEvent,
			"d": map[string]any{
				"eventType": "ReplayBufferSaved",
				"eventData": map[string]any{"savedReplayPath": `C:\external\button.mkv`},
			},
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
			case "SaveReplayBuffer":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
					},
				})
				go func() {
					time.Sleep(30 * time.Millisecond)
					_ = conn.WriteJSON(map[string]any{
						"op": opEvent,
						"d": map[string]any{
							"eventType": "ReplayBufferSaved",
							"eventData": map[string]any{"savedReplayPath": savedPath},
						},
					})
				}()
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := NewClient(wsURL, password, 5*time.Second, nil)
	go client.Run(ctx)

	// Wait for connection + initial Replay Buffer status sync.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		if st.Connected && st.ReplayBufferActive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := client.Status()
	if !st.Connected || !st.ReplayBufferActive {
		t.Fatalf("expected OBS connected & replay buffer active, got %+v", st)
	}

	gotPath, err := client.SaveReplayBuffer(ctx)
	if err != nil {
		t.Fatalf("SaveReplayBuffer: %v", err)
	}
	if gotPath != savedPath {
		t.Fatalf("SaveReplayBuffer = %q, want %q", gotPath, savedPath)
	}
}
