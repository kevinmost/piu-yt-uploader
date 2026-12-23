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

func TestOBSClientRecordStatusAndFileChanged(t *testing.T) {
	const (
		password  = "super-secret-obs"
		salt      = "test-salt-123"
		challenge = "test-challenge-456"
		recordDir = `C:\Users\arcade\Videos`
		chunk1    = `C:\Users\arcade\Videos\2026-12-22 15-00-00.mkv`
		chunk2    = `C:\Users\arcade\Videos\2026-12-22 15-05-00.mkv`
	)
	expectedAuth := computeOBSAuth(password, salt, challenge)

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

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
			case "GetRecordStatus":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData": map[string]any{
							"outputActive": true,
							"outputPath":   chunk1,
						},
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
				// Simulate automatic file rollover.
				_ = conn.WriteJSON(map[string]any{
					"op": opEvent,
					"d": map[string]any{
						"eventType": "RecordFileChanged",
						"eventData": map[string]any{"newOutputPath": chunk2},
					},
				})
				// Simulate stopping state followed by stopped state without outputPath.
				_ = conn.WriteJSON(map[string]any{
					"op": opEvent,
					"d": map[string]any{
						"eventType": "RecordStateChanged",
						"eventData": map[string]any{
							"outputActive": false,
							"outputState":  "OBS_WEBSOCKET_OUTPUT_STOPPING",
							"outputPath":   "",
						},
					},
				})
				_ = conn.WriteJSON(map[string]any{
					"op": opEvent,
					"d": map[string]any{
						"eventType": "RecordStateChanged",
						"eventData": map[string]any{
							"outputActive": false,
							"outputState":  "OBS_WEBSOCKET_OUTPUT_STOPPED",
							"outputPath":   "",
						},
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
	var gotDir string
	var closed []string

	client := NewClient(wsURL, password, nil)
	client.OnRecordDirectory(func(dir string) {
		mu.Lock()
		gotDir = dir
		mu.Unlock()
	})
	client.OnRecordChunkClosed(func(path string) {
		mu.Lock()
		closed = append(closed, path)
		mu.Unlock()
	})
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := gotDir == recordDir && len(closed) >= 2
		mu.Unlock()
		if done && !client.Status().RecordingActive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	st := client.Status()
	if !st.Connected || st.RecordingActive || st.CurrentRecordPath != "" || st.RecordDirectory != recordDir {
		t.Fatalf("unexpected OBS status: %+v", st)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotDir != recordDir {
		t.Fatalf("OnRecordDirectory = %q, want %q", gotDir, recordDir)
	}
	if len(closed) != 2 || closed[0] != chunk1 || closed[1] != chunk2 {
		t.Fatalf("OnRecordChunkClosed = %v, want [%q %q]", closed, chunk1, chunk2)
	}
}

func TestOBSClientAutoStartRecording(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var mu sync.Mutex
	startCalled := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		_ = conn.WriteJSON(map[string]any{
			"op": opHello,
			"d":  map[string]any{"obsWebSocketVersion": "5.5.0", "rpcVersion": 1},
		})
		var env wsEnvelope
		if err := conn.ReadJSON(&env); err != nil || env.Op != opIdentify {
			return
		}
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
			case "GetRecordStatus":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": false, "outputPath": ""},
					},
				})
			case "GetRecordDirectory":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"recordDirectory": "/recordings"},
					},
				})
			case "StartRecord":
				mu.Lock()
				startCalled = true
				mu.Unlock()
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
					},
				})
				_ = conn.WriteJSON(map[string]any{
					"op": opEvent,
					"d": map[string]any{
						"eventType": "RecordStateChanged",
						"eventData": map[string]any{
							"outputActive": true,
							"outputState":  "OBS_WEBSOCKET_OUTPUT_STARTED",
							"outputPath":   "/recordings/auto.mkv",
						},
					},
				})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := NewClient(wsURL, "", nil)
	client.SetAutoStartRecording(true)
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		mu.Lock()
		called := startCalled
		mu.Unlock()
		if called && st.RecordingActive && st.CurrentRecordPath == "/recordings/auto.mkv" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("auto-start did not complete: startCalled=%v status=%+v", startCalled, client.Status())
}

func TestOBSClientAutoStartFailureKeepsConnection(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		_ = conn.WriteJSON(map[string]any{
			"op": opHello,
			"d":  map[string]any{"obsWebSocketVersion": "5.5.0", "rpcVersion": 1},
		})
		var env wsEnvelope
		if err := conn.ReadJSON(&env); err != nil || env.Op != opIdentify {
			return
		}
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
			case "GetRecordStatus":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": false},
					},
				})
			case "GetRecordDirectory":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"recordDirectory": "/recordings"},
					},
				})
			case "StartRecord":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": false, "code": 500, "comment": "encoder busy"},
					},
				})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := NewClient(wsURL, "", nil)
	client.SetAutoStartRecording(true)
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		if st.Connected && strings.Contains(st.Error, "encoder busy") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected connected status with StartRecord error, got %+v", client.Status())
}

func TestOBSClientSplitRecordFile(t *testing.T) {
	const (
		chunk1 = "/recordings/part1.mkv"
		chunk2 = "/recordings/part2.mkv"
	)

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		_ = conn.WriteJSON(map[string]any{
			"op": opHello,
			"d":  map[string]any{"obsWebSocketVersion": "5.5.0", "rpcVersion": 1},
		})
		var env wsEnvelope
		if err := conn.ReadJSON(&env); err != nil || env.Op != opIdentify {
			return
		}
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
			case "GetRecordStatus":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": true, "outputPath": chunk1},
					},
				})
			case "GetRecordDirectory":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"recordDirectory": "/recordings"},
					},
				})
			case "SplitRecordFile":
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
					},
				})
				_ = conn.WriteJSON(map[string]any{
					"op": opEvent,
					"d": map[string]any{
						"eventType": "RecordFileChanged",
						"eventData": map[string]any{"newOutputPath": chunk2},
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
	var gotClosed string

	client := NewClient(wsURL, "", nil)
	client.OnRecordChunkClosed(func(path string) {
		mu.Lock()
		gotClosed = path
		mu.Unlock()
	})
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		if st.Connected && st.RecordingActive && st.CurrentRecordPath == chunk1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	closedPath, err := client.SplitRecordFile(ctx)
	if err != nil {
		t.Fatalf("SplitRecordFile: %v", err)
	}
	if closedPath != chunk1 {
		t.Fatalf("SplitRecordFile returned %q, want %q", closedPath, chunk1)
	}
	if st := client.Status(); st.CurrentRecordPath != chunk2 || !st.RecordingActive {
		t.Fatalf("status after split = %+v, want active path %q", st, chunk2)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotClosed != chunk1 {
		t.Fatalf("OnRecordChunkClosed = %q, want %q", gotClosed, chunk1)
	}
}
