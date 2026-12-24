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

func TestOBSClientAutoRestartsAfterRecordingStops(t *testing.T) {
	const (
		chunk1 = "/recordings/part1.mkv"
		chunk2 = "/recordings/part2.mkv"
	)

	upgrader := websocket.Upgrader{}
	var (
		mu          sync.Mutex
		active      = true
		outputPath  = chunk1
		startCalls  = 0
		stoppedSent = false
	)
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
				mu.Lock()
				a, p := active, outputPath
				mu.Unlock()
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": a, "outputPaused": false, "outputPath": p},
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
				mu.Lock()
				shouldSendStop := !stoppedSent
				if shouldSendStop {
					stoppedSent = true
					active = false
					outputPath = ""
				}
				mu.Unlock()
				if shouldSendStop {
					_ = conn.WriteJSON(map[string]any{
						"op": opEvent,
						"d": map[string]any{
							"eventType": "RecordStateChanged",
							"eventData": map[string]any{
								"outputActive": false,
								"outputState":  "OBS_WEBSOCKET_OUTPUT_STOPPED",
								"outputPath":   chunk1,
							},
						},
					})
				}
			case "StartRecord":
				mu.Lock()
				startCalls++
				active = true
				outputPath = chunk2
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
							"outputPath":   chunk2,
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

	var (
		closedMu sync.Mutex
		closed   []string
	)
	client := NewClient(wsURL, "", nil)
	client.SetAutoStartRecording(true)
	client.recordRestartDelay = 20 * time.Millisecond
	client.recordRetryBase = 30 * time.Millisecond
	client.recordCheckInterval = 1 * time.Second
	client.OnRecordChunkClosed(func(path string) {
		closedMu.Lock()
		closed = append(closed, path)
		closedMu.Unlock()
	})
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		mu.Lock()
		calls := startCalls
		mu.Unlock()
		closedMu.Lock()
		closedCount := len(closed)
		closedMu.Unlock()
		if calls == 1 && closedCount == 1 && st.RecordingActive && st.CurrentRecordPath == chunk2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st := client.Status()
	mu.Lock()
	calls := startCalls
	mu.Unlock()
	closedMu.Lock()
	defer closedMu.Unlock()
	if calls != 1 || !st.RecordingActive || st.CurrentRecordPath != chunk2 {
		t.Fatalf("expected auto-restart to recover recording: startCalls=%d status=%+v", calls, st)
	}
	if len(closed) != 1 || closed[0] != chunk1 {
		t.Fatalf("OnRecordChunkClosed = %v, want [%q]", closed, chunk1)
	}
}

func TestOBSClientRetriesAutoStartAfterTransientFailure(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		mu         sync.Mutex
		active     = false
		outputPath = ""
		startCalls = 0
		sawErr     = false
	)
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
				mu.Lock()
				a, p := active, outputPath
				mu.Unlock()
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": a, "outputPaused": false, "outputPath": p},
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
				startCalls++
				n := startCalls
				if n >= 2 {
					active = true
					outputPath = "/recordings/recovered.mkv"
				}
				mu.Unlock()
				if n == 1 {
					_ = conn.WriteJSON(map[string]any{
						"op": opRequestResponse,
						"d": map[string]any{
							"requestType":   req.RequestType,
							"requestId":     req.RequestID,
							"requestStatus": map[string]any{"result": false, "code": 500, "comment": "encoder warming up"},
						},
					})
					continue
				}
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
							"outputPath":   "/recordings/recovered.mkv",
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
	client.recordRestartDelay = 20 * time.Millisecond
	client.recordRetryBase = 40 * time.Millisecond
	client.recordCheckInterval = 1 * time.Second
	client.OnStatusChange(func(st Status) {
		if strings.Contains(st.Error, "encoder warming up") {
			mu.Lock()
			sawErr = true
			mu.Unlock()
		}
	})
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		mu.Lock()
		calls := startCalls
		mu.Unlock()
		if calls >= 2 && st.RecordingActive && st.Error == "" && st.CurrentRecordPath == "/recordings/recovered.mkv" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st := client.Status()
	mu.Lock()
	calls := startCalls
	hadErr := sawErr
	mu.Unlock()
	if !hadErr {
		t.Fatalf("expected transient StartRecord error to be surfaced before retry")
	}
	if calls < 2 || !st.RecordingActive || st.Error != "" || st.CurrentRecordPath != "/recordings/recovered.mkv" {
		t.Fatalf("expected retry to recover and clear error: calls=%d status=%+v", calls, st)
	}
}

func TestOBSClientAutoResumesPausedRecording(t *testing.T) {
	const activeChunk = "/recordings/active.mkv"

	upgrader := websocket.Upgrader{}
	var (
		mu          sync.Mutex
		paused      = false
		resumeCalls = 0
		pausedSent  = false
	)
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
				mu.Lock()
				p := paused
				mu.Unlock()
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": true, "outputPaused": p, "outputPath": activeChunk},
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
				mu.Lock()
				shouldPause := !pausedSent
				if shouldPause {
					pausedSent = true
					paused = true
				}
				mu.Unlock()
				if shouldPause {
					_ = conn.WriteJSON(map[string]any{
						"op": opEvent,
						"d": map[string]any{
							"eventType": "RecordStateChanged",
							"eventData": map[string]any{
								"outputActive": true,
								"outputState":  "OBS_WEBSOCKET_OUTPUT_PAUSED",
								"outputPath":   activeChunk,
							},
						},
					})
				}
			case "ResumeRecord":
				mu.Lock()
				resumeCalls++
				paused = false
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
							"outputState":  "OBS_WEBSOCKET_OUTPUT_RESUMED",
							"outputPath":   activeChunk,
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

	var (
		closedMu sync.Mutex
		closed   []string
	)
	client := NewClient(wsURL, "", nil)
	client.SetAutoStartRecording(true)
	client.recordRestartDelay = 20 * time.Millisecond
	client.recordRetryBase = 30 * time.Millisecond
	client.recordCheckInterval = 1 * time.Second
	client.OnRecordChunkClosed(func(path string) {
		closedMu.Lock()
		closed = append(closed, path)
		closedMu.Unlock()
	})
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		mu.Lock()
		calls := resumeCalls
		mu.Unlock()
		if calls == 1 && st.RecordingActive && st.CurrentRecordPath == activeChunk {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st := client.Status()
	mu.Lock()
	calls := resumeCalls
	mu.Unlock()
	closedMu.Lock()
	defer closedMu.Unlock()
	if calls != 1 || !st.RecordingActive || st.CurrentRecordPath != activeChunk {
		t.Fatalf("expected auto-resume to restore recording: resumeCalls=%d status=%+v", calls, st)
	}
	if len(closed) != 0 {
		t.Fatalf("expected paused recording not to close active chunk, got %v", closed)
	}
}

func TestOBSClientPeriodicCheckStartsRecordingIfMissedEvent(t *testing.T) {
	const (
		chunk1 = "/recordings/chunk1.mkv"
		chunk2 = "/recordings/chunk2.mkv"
	)

	upgrader := websocket.Upgrader{}
	var (
		mu         sync.Mutex
		statusReqs = 0
		active     = true
		outputPath = chunk1
		startCalls = 0
	)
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
				mu.Lock()
				statusReqs++
				// Simulate recording silently stopping after initial status check without sending RecordStateChanged.
				if statusReqs == 2 && startCalls == 0 {
					active = false
					outputPath = ""
				}
				a, p := active, outputPath
				mu.Unlock()
				_ = conn.WriteJSON(map[string]any{
					"op": opRequestResponse,
					"d": map[string]any{
						"requestType":   req.RequestType,
						"requestId":     req.RequestID,
						"requestStatus": map[string]any{"result": true, "code": 100},
						"responseData":  map[string]any{"outputActive": a, "outputPaused": false, "outputPath": p},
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
				startCalls++
				active = true
				outputPath = chunk2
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
							"outputPath":   chunk2,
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

	var (
		closedMu sync.Mutex
		closed   []string
	)
	client := NewClient(wsURL, "", nil)
	client.SetAutoStartRecording(true)
	client.recordCheckInterval = 30 * time.Millisecond
	client.recordRestartDelay = 10 * time.Millisecond
	client.recordRetryBase = 30 * time.Millisecond
	client.OnRecordChunkClosed(func(path string) {
		closedMu.Lock()
		closed = append(closed, path)
		closedMu.Unlock()
	})
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := client.Status()
		mu.Lock()
		calls := startCalls
		mu.Unlock()
		if calls == 1 && st.RecordingActive && st.CurrentRecordPath == chunk2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st := client.Status()
	mu.Lock()
	calls := startCalls
	mu.Unlock()
	closedMu.Lock()
	defer closedMu.Unlock()
	if calls != 1 || !st.RecordingActive || st.CurrentRecordPath != chunk2 {
		t.Fatalf("expected periodic check to restart silently stopped recording: startCalls=%d status=%+v", calls, st)
	}
	if len(closed) != 1 || closed[0] != chunk1 {
		t.Fatalf("expected periodic check to close previous chunk %q, got %v", chunk1, closed)
	}
}
