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

type mockOBSProfileServer struct {
	mu            sync.Mutex
	writeMu       sync.Mutex
	profileName   string
	params        map[string]string
	defaults      map[string]string
	recording     bool
	recordDir     string
	events        []string
	conn          *websocket.Conn
	subscriptions int
}

func (m *mockOBSProfileServer) writeJSON(conn *websocket.Conn, v any) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return conn.WriteJSON(v)
}

func newMockOBSProfileServer(t *testing.T, profileName string, params map[string]string) (*httptest.Server, *mockOBSProfileServer) {
	t.Helper()
	m := &mockOBSProfileServer{
		profileName: profileName,
		params:      make(map[string]string),
		defaults:    make(map[string]string),
		recordDir:   `C:\Videos`,
	}
	for k, v := range params {
		m.params[k] = v
	}

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		m.mu.Lock()
		m.conn = conn
		m.mu.Unlock()

		_ = m.writeJSON(conn, map[string]any{
			"op": opHello,
			"d":  map[string]any{"obsWebSocketVersion": "5.5.0", "rpcVersion": 1},
		})
		var env wsEnvelope
		if err := conn.ReadJSON(&env); err != nil || env.Op != opIdentify {
			return
		}
		var ident identifyData
		_ = json.Unmarshal(env.D, &ident)
		m.mu.Lock()
		m.subscriptions = ident.EventSubscriptions
		m.mu.Unlock()

		_ = m.writeJSON(conn, map[string]any{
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

			var respData any = map[string]any{}
			ok := true
			code := 100
			comment := ""

			m.mu.Lock()
			switch req.RequestType {
			case "GetProfileList":
				respData = map[string]any{
					"currentProfileName": m.profileName,
					"profiles":           []string{m.profileName, "Other"},
				}
			case "GetProfileParameter":
				cat, _ := req.RequestData["parameterCategory"].(string)
				name, _ := req.RequestData["parameterName"].(string)
				key := cat + "/" + name
				var valPtr, defPtr any
				if v, exists := m.params[key]; exists {
					valPtr = v
				}
				if d, exists := m.defaults[key]; exists {
					defPtr = d
				}
				respData = map[string]any{
					"parameterValue":        valPtr,
					"defaultParameterValue": defPtr,
				}
			case "SetProfileParameter":
				cat, _ := req.RequestData["parameterCategory"].(string)
				name, _ := req.RequestData["parameterName"].(string)
				val, _ := req.RequestData["parameterValue"].(string)
				key := cat + "/" + name
				m.params[key] = val
				m.events = append(m.events, "set:"+key+"="+val)
			case "GetRecordStatus":
				path := ""
				if m.recording {
					path = m.recordDir + `\active.mkv`
				}
				respData = map[string]any{
					"outputActive": m.recording,
					"outputPath":   path,
				}
			case "GetRecordDirectory":
				respData = map[string]any{"recordDirectory": m.recordDir}
			case "SetRecordDirectory":
				dir, _ := req.RequestData["recordDirectory"].(string)
				m.recordDir = dir
				m.events = append(m.events, "setdir:"+dir)
			case "StopRecord":
				m.recording = false
				m.events = append(m.events, "stop")
				respData = map[string]any{"outputPath": m.recordDir + `\stopped.mkv`}
			case "StartRecord":
				m.recording = true
				m.events = append(m.events, "start")
			default:
				ok = false
				code = 204
				comment = "unknown request"
			}
			m.mu.Unlock()

			_ = m.writeJSON(conn, map[string]any{
				"op": opRequestResponse,
				"d": map[string]any{
					"requestType": req.RequestType,
					"requestId":   req.RequestID,
					"requestStatus": map[string]any{
						"result":  ok,
						"code":    code,
						"comment": comment,
					},
					"responseData": respData,
				},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, m
}

func TestInspectAndConfigureDVRProfileAlreadyAdvanced(t *testing.T) {
	srv, mock := newMockOBSProfileServer(t, "ArcadeCab", map[string]string{
		"Output/Mode":            "Advanced",
		"AdvOut/RecType":         "Standard",
		"AdvOut/RecFormat2":      "hybrid_mp4",
		"AdvOut/RecSplitFile":    "false",
		"AdvOut/RecSplitFileType": "Size",
		"AdvOut/RecSplitFileTime": "15",
		"AdvOut/RecFilePath":     `D:\OldVideos`,
	})
	mock.recording = true

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, closeFn, err := ConnectOnce(ctx, wsURL, "", nil)
	if err != nil {
		t.Fatalf("ConnectOnce: %v", err)
	}
	defer closeFn()

	report, err := client.InspectDVRProfile(ctx, 5, `D:\DVR`)
	if err != nil {
		t.Fatalf("InspectDVRProfile: %v", err)
	}
	if report.ProfileName != "ArcadeCab" {
		t.Fatalf("ProfileName = %q, want ArcadeCab", report.ProfileName)
	}
	if report.SplitConfigOK {
		t.Fatalf("expected SplitConfigOK=false")
	}
	if !strings.Contains(report.WarningSummary(), "hybrid_mp4") || !strings.Contains(report.WarningSummary(), "configure-obs") {
		t.Fatalf("unexpected WarningSummary: %q", report.WarningSummary())
	}

	res, err := client.ConfigureDVRProfile(ctx, ConfigureDVROptions{
		ChunkMinutes:     5,
		RecordDir:        `D:\DVR`,
		RestartRecording: true,
	})
	if err != nil {
		t.Fatalf("ConfigureDVRProfile: %v", err)
	}
	if !res.WasRecording || !res.RestartedRecording {
		t.Fatalf("expected WasRecording=true and RestartedRecording=true, got %+v", res)
	}
	if res.RequiresOBSRestart {
		t.Fatalf("expected RequiresOBSRestart=false when already in Advanced mode")
	}

	mock.mu.Lock()
	if mock.params["AdvOut/RecFormat2"] != "mkv" ||
		mock.params["AdvOut/RecSplitFile"] != "true" ||
		mock.params["AdvOut/RecSplitFileType"] != "Time" ||
		mock.params["AdvOut/RecSplitFileTime"] != "5" ||
		mock.params["AdvOut/RecFilePath"] != `D:\DVR` {
		mock.mu.Unlock()
		t.Fatalf("unexpected updated params: %+v", mock.params)
	}
	if !mock.recording || mock.recordDir != `D:\DVR` {
		rec, dir := mock.recording, mock.recordDir
		mock.mu.Unlock()
		t.Fatalf("expected recording restarted and recordDir updated, got recording=%v dir=%q", rec, dir)
	}
	if len(mock.events) == 0 || mock.events[0] != "stop" || mock.events[len(mock.events)-1] != "start" {
		evs := append([]string(nil), mock.events...)
		mock.mu.Unlock()
		t.Fatalf("expected stop before sets and start after, got events=%v", evs)
	}
	mock.mu.Unlock()

	// Re-inspect should now be fully compliant with zero changes.
	report2, err := client.InspectDVRProfile(ctx, 5, `D:\DVR`)
	if err != nil {
		t.Fatalf("re-InspectDVRProfile: %v", err)
	}
	if !report2.SplitConfigOK || len(report2.Changes) != 0 || report2.WarningSummary() != "" {
		t.Fatalf("expected clean report after configure, got %+v", report2)
	}
}

func TestConfigureDVRProfileSimpleToAdvanced(t *testing.T) {
	srv, mock := newMockOBSProfileServer(t, "Untitled", map[string]string{
		"Output/Mode":           "Simple",
		"SimpleOutput/FilePath": `C:\StreamRecordings`,
	})
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, closeFn, err := ConnectOnce(ctx, wsURL, "", nil)
	if err != nil {
		t.Fatalf("ConnectOnce: %v", err)
	}
	defer closeFn()

	res, err := client.ConfigureDVRProfile(ctx, ConfigureDVROptions{
		ChunkMinutes:     10,
		RestartRecording: true,
	})
	if err != nil {
		t.Fatalf("ConfigureDVRProfile: %v", err)
	}
	if !res.RequiresOBSRestart {
		t.Fatalf("expected RequiresOBSRestart=true when switching from Simple to Advanced")
	}
	if res.RestartedRecording {
		t.Fatalf("expected RestartedRecording=false when not previously recording and OBS restart required")
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.params["Output/Mode"] != "Advanced" ||
		mock.params["AdvOut/RecFilePath"] != `C:\StreamRecordings` ||
		mock.params["AdvOut/RecEncoder"] != "none" ||
		mock.params["AdvOut/RecFormat2"] != "mkv" ||
		mock.params["AdvOut/RecSplitFile"] != "true" ||
		mock.params["AdvOut/RecSplitFileType"] != "Time" ||
		mock.params["AdvOut/RecSplitFileTime"] != "10" {
		t.Fatalf("unexpected Simple->Advanced params: %+v", mock.params)
	}
}

func TestClientProfileDriftDetectionAndProfileChanged(t *testing.T) {
	srv, mock := newMockOBSProfileServer(t, "BadProfile", map[string]string{
		"Output/Mode":            "Advanced",
		"AdvOut/RecType":         "Standard",
		"AdvOut/RecFormat2":      "mkv",
		"AdvOut/RecSplitFile":    "false",
		"AdvOut/RecSplitFileType": "Time",
		"AdvOut/RecSplitFileTime": "5",
	})
	mock.recording = true

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := NewClient(wsURL, "", nil)
	client.SetTargetChunkMinutes(5)
	go client.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if client.Status().ProfileChecked {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	st := client.Status()
	if !st.ProfileChecked || st.SplitConfigOK {
		t.Fatalf("expected ProfileChecked=true and SplitConfigOK=false, got %+v", st)
	}
	if !strings.Contains(st.ConfigWarning, "Automatic File Splitting is disabled") {
		t.Fatalf("unexpected ConfigWarning: %q", st.ConfigWarning)
	}

	mock.mu.Lock()
	if mock.subscriptions&(eventSubscriptionOutputs|eventSubscriptionConfig) != (eventSubscriptionOutputs | eventSubscriptionConfig) {
		t.Fatalf("expected Config+Outputs subscriptions, got %d", mock.subscriptions)
	}
	// Fix profile and emit CurrentProfileChanged.
	mock.profileName = "GoodProfile"
	mock.params["AdvOut/RecSplitFile"] = "true"
	conn := mock.conn
	mock.mu.Unlock()

	if err := mock.writeJSON(conn, map[string]any{
		"op": opEvent,
		"d": map[string]any{
			"eventType": "CurrentProfileChanged",
			"eventData": map[string]any{"profileName": "GoodProfile"},
		},
	}); err != nil {
		t.Fatalf("write CurrentProfileChanged: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st = client.Status()
		if st.SplitConfigOK && st.ConfigWarning == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !st.SplitConfigOK || st.ConfigWarning != "" {
		t.Fatalf("expected drift warning cleared after CurrentProfileChanged, got %+v", st)
	}
}
