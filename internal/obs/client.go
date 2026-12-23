package obs

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// OBS WebSocket v5 opcodes.
const (
	opHello           = 0
	opIdentify        = 1
	opIdentified      = 2
	opEvent           = 5
	opRequest         = 6
	opRequestResponse = 7

	// EventSubscriptionOutputs (1 << 6) covers RecordStateChanged and RecordFileChanged.
	eventSubscriptionOutputs = 1 << 6
)

// Status describes the live state of OBS and its continuous recording output.
type Status struct {
	Connected         bool   `json:"connected"`
	RecordingActive   bool   `json:"recording_active"`
	OBSVersion        string `json:"obs_version,omitempty"`
	RecordDirectory   string `json:"-"`
	CurrentRecordPath string `json:"-"`
	Error             string `json:"error,omitempty"`
}

// Client maintains a persistent OBS WebSocket v5 connection.
// It auto-detects OBS's recording directory, tracks active recording files across
// SplitRecordFile / RecordFileChanged rollovers, optionally auto-starts recording on connect,
// and notifies listeners when a recording chunk closes.
type Client struct {
	url      string
	password string
	logger   *slog.Logger

	saveMu sync.Mutex

	mu                 sync.RWMutex
	conn               *websocket.Conn
	writeMu            sync.Mutex
	status             Status
	autoStartRecording bool
	pendingReqs        map[string]chan requestResponseData
	splitWaiter        chan string
	onStatus           func(Status)
	onRecordDir        func(string)
	onChunkClosed      func(string)
	reqSeq             atomic.Uint64
}

// NewClient constructs an OBS WebSocket v5 client. Call Run(ctx) in a goroutine to connect.
func NewClient(wsURL, password string, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		url:         wsURL,
		password:    password,
		logger:      logger,
		pendingReqs: make(map[string]chan requestResponseData),
	}
}

// SetAutoStartRecording configures whether the client starts recording on connect if idle.
func (c *Client) SetAutoStartRecording(enabled bool) {
	c.mu.Lock()
	c.autoStartRecording = enabled
	c.mu.Unlock()
}

// OnStatusChange registers a callback invoked whenever the OBS connection or recording status changes.
func (c *Client) OnStatusChange(fn func(Status)) {
	c.mu.Lock()
	c.onStatus = fn
	c.mu.Unlock()
}

// OnRecordDirectory registers a callback invoked whenever OBS reports its recording directory.
func (c *Client) OnRecordDirectory(fn func(string)) {
	c.mu.Lock()
	c.onRecordDir = fn
	c.mu.Unlock()
}

// OnRecordChunkClosed registers a callback invoked when a recording chunk closes
// due to a RecordFileChanged rollover or recording stop.
func (c *Client) OnRecordChunkClosed(fn func(string)) {
	c.mu.Lock()
	c.onChunkClosed = fn
	c.mu.Unlock()
}

// Status returns a snapshot of the current OBS status.
func (c *Client) Status() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.status
}

func (c *Client) updateStatus(mutate func(*Status)) {
	c.mu.Lock()
	prev := c.status
	mutate(&c.status)
	curr := c.status
	cb := c.onStatus
	c.mu.Unlock()

	if prev != curr && cb != nil {
		cb(curr)
	}
}

// Run maintains the OBS WebSocket connection with exponential backoff until ctx is canceled.
func (c *Client) Run(ctx context.Context) {
	if c.url == "" {
		return
	}
	backoff := 1 * time.Second
	const maxBackoff = 15 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		err := c.connectAndServe(ctx)
		if ctx.Err() != nil {
			return
		}

		errMsg := "Disconnected from OBS WebSocket"
		if err != nil {
			errMsg = err.Error()
			c.logger.Warn("OBS WebSocket connection ended", "err", err, "retry_in", backoff)
		}
		c.updateStatus(func(s *Status) {
			s.Connected = false
			s.RecordingActive = false
			s.CurrentRecordPath = ""
			s.Error = errMsg
		})

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

type wsEnvelope struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
}

type helloData struct {
	OBSWebSocketVersion string `json:"obsWebSocketVersion"`
	RPCVersion          int    `json:"rpcVersion"`
	Authentication      *struct {
		Challenge string `json:"challenge"`
		Salt      string `json:"salt"`
	} `json:"authentication"`
}

type identifyData struct {
	RPCVersion         int    `json:"rpcVersion"`
	Authentication     string `json:"authentication,omitempty"`
	EventSubscriptions int    `json:"eventSubscriptions"`
}

type eventData struct {
	EventType string          `json:"eventType"`
	EventData json.RawMessage `json:"eventData"`
}

type requestData struct {
	RequestType string         `json:"requestType"`
	RequestID   string         `json:"requestId"`
	RequestData map[string]any `json:"requestData,omitempty"`
}

type requestResponseData struct {
	RequestType   string `json:"requestType"`
	RequestID     string `json:"requestId"`
	RequestStatus struct {
		Result  bool   `json:"result"`
		Code    int    `json:"code"`
		Comment string `json:"comment"`
	} `json:"requestStatus"`
	ResponseData json.RawMessage `json:"responseData"`
}

func (c *Client) connectAndServe(ctx context.Context) error {
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.DialContext(ctx, c.url, nil)
	if err != nil {
		return fmt.Errorf("cannot reach OBS at %s: %w", c.url, err)
	}
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		for id, ch := range c.pendingReqs {
			close(ch)
			delete(c.pendingReqs, id)
		}
		c.mu.Unlock()
		_ = conn.Close()
	}()

	// Close websocket when context is canceled.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	// Step 1: Read Hello (op 0).
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var env wsEnvelope
	if err := conn.ReadJSON(&env); err != nil {
		return fmt.Errorf("read OBS hello: %w", err)
	}
	if env.Op != opHello {
		return fmt.Errorf("expected OBS Hello (op 0), got op %d", env.Op)
	}
	var hello helloData
	if err := json.Unmarshal(env.D, &hello); err != nil {
		return fmt.Errorf("parse OBS hello: %w", err)
	}

	// Step 2: Send Identify (op 1).
	ident := identifyData{
		RPCVersion:         1,
		EventSubscriptions: eventSubscriptionOutputs,
	}
	if hello.Authentication != nil {
		if c.password == "" {
			return errors.New("OBS WebSocket requires a password (set obs_ws_password / OBS_WS_PASSWORD)")
		}
		ident.Authentication = computeOBSAuth(c.password, hello.Authentication.Salt, hello.Authentication.Challenge)
	}
	if err := conn.WriteJSON(map[string]any{"op": opIdentify, "d": ident}); err != nil {
		return fmt.Errorf("send OBS identify: %w", err)
	}

	// Step 3: Read Identified (op 2).
	if err := conn.ReadJSON(&env); err != nil {
		return fmt.Errorf("read OBS identified (check password): %w", err)
	}
	if env.Op != opIdentified {
		return fmt.Errorf("OBS authentication failed (expected op 2, got op %d)", env.Op)
	}
	_ = conn.SetReadDeadline(time.Time{})

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	c.logger.Info("Connected to OBS WebSocket", "url", c.url, "obs_ws_version", hello.OBSWebSocketVersion)
	c.updateStatus(func(s *Status) {
		s.Connected = true
		s.OBSVersion = hello.OBSWebSocketVersion
		s.Error = ""
	})

	// Query initial recording status and recording directory asynchronously.
	go c.syncInitialState(ctx)

	// Main read loop.
	for {
		var msg wsEnvelope
		if err := conn.ReadJSON(&msg); err != nil {
			return err
		}
		switch msg.Op {
		case opRequestResponse:
			var resp requestResponseData
			if err := json.Unmarshal(msg.D, &resp); err == nil {
				c.mu.Lock()
				ch, ok := c.pendingReqs[resp.RequestID]
				if ok {
					delete(c.pendingReqs, resp.RequestID)
				}
				c.mu.Unlock()
				if ok {
					ch <- resp
				}
			}
		case opEvent:
			var ev eventData
			if err := json.Unmarshal(msg.D, &ev); err == nil {
				c.handleEvent(ev)
			}
		}
	}
}

func (c *Client) syncInitialState(ctx context.Context) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	gotStatus := false
	outputActive := false

	// 1. Recording status.
	if resp, err := c.sendRequest(reqCtx, "GetRecordStatus", nil); err != nil {
		c.logger.Warn("GetRecordStatus failed", "err", err)
	} else if !resp.RequestStatus.Result {
		c.updateStatus(func(s *Status) {
			s.RecordingActive = false
			s.CurrentRecordPath = ""
			if resp.RequestStatus.Comment != "" {
				s.Error = resp.RequestStatus.Comment
			}
		})
	} else {
		var payload struct {
			OutputActive bool   `json:"outputActive"`
			OutputPath   string `json:"outputPath"`
		}
		if err := json.Unmarshal(resp.ResponseData, &payload); err == nil {
			gotStatus = true
			outputActive = payload.OutputActive
			c.updateStatus(func(s *Status) {
				s.RecordingActive = payload.OutputActive
				s.CurrentRecordPath = payload.OutputPath
				s.Error = ""
			})
			if payload.OutputPath != "" {
				c.setRecordDirectory(parentDir(payload.OutputPath))
			}
		}
	}

	// 2. Recording output directory.
	if resp, err := c.sendRequest(reqCtx, "GetRecordDirectory", nil); err != nil {
		c.logger.Warn("GetRecordDirectory failed", "err", err)
	} else if resp.RequestStatus.Result {
		var payload struct {
			RecordDirectory string `json:"recordDirectory"`
		}
		if err := json.Unmarshal(resp.ResponseData, &payload); err == nil && payload.RecordDirectory != "" {
			c.setRecordDirectory(payload.RecordDirectory)
		}
	}

	// 3. Auto-start recording when configured and idle.
	c.mu.RLock()
	autoStart := c.autoStartRecording
	c.mu.RUnlock()
	if gotStatus && autoStart && !outputActive {
		c.logger.Info("OBS recording is not active; auto-starting recording")
		if err := c.StartRecord(reqCtx); err != nil {
			c.logger.Warn("Auto-start OBS recording failed", "err", err)
			c.updateStatus(func(s *Status) {
				s.Error = err.Error()
			})
		}
	}
}

func (c *Client) setRecordDirectory(dir string) {
	if dir == "" {
		return
	}
	c.mu.Lock()
	prev := c.status.RecordDirectory
	c.status.RecordDirectory = dir
	cb := c.onRecordDir
	c.mu.Unlock()

	if dir != prev {
		c.logger.Info("Detected OBS recording directory", "dir", dir)
		if cb != nil {
			cb(dir)
		}
	}
}

func (c *Client) handleEvent(ev eventData) {
	switch ev.EventType {
	case "RecordStateChanged":
		var payload struct {
			OutputActive bool   `json:"outputActive"`
			OutputState  string `json:"outputState"`
			OutputPath   string `json:"outputPath"`
		}
		if err := json.Unmarshal(ev.EventData, &payload); err != nil {
			return
		}
		c.logger.Info("OBS RecordStateChanged", "active", payload.OutputActive, "state", payload.OutputState, "path", payload.OutputPath)
		if payload.OutputPath != "" {
			c.setRecordDirectory(parentDir(payload.OutputPath))
		}

		var (
			closedPath string
			statusCB   func(Status)
			closedCB   func(string)
			prevStatus Status
			currStatus Status
		)
		isStopping := payload.OutputState == "OBS_WEBSOCKET_OUTPUT_STOPPING"

		c.mu.Lock()
		prevStatus = c.status
		prevPath := c.status.CurrentRecordPath
		c.status.RecordingActive = payload.OutputActive
		if payload.OutputActive {
			c.status.Error = ""
			if payload.OutputPath != "" {
				c.status.CurrentRecordPath = payload.OutputPath
			}
		} else if !isStopping {
			closedPath = payload.OutputPath
			if closedPath == "" {
				closedPath = prevPath
			}
			c.status.CurrentRecordPath = ""
			closedCB = c.onChunkClosed
		}
		currStatus = c.status
		statusCB = c.onStatus
		c.mu.Unlock()

		if prevStatus != currStatus && statusCB != nil {
			statusCB(currStatus)
		}
		if closedPath != "" && closedCB != nil {
			closedCB(closedPath)
		}

	case "RecordFileChanged":
		var payload struct {
			NewOutputPath string `json:"newOutputPath"`
		}
		if err := json.Unmarshal(ev.EventData, &payload); err != nil || payload.NewOutputPath == "" {
			return
		}
		c.logger.Info("OBS RecordFileChanged", "new_path", payload.NewOutputPath)
		c.setRecordDirectory(parentDir(payload.NewOutputPath))

		c.mu.Lock()
		prevStatus := c.status
		prevPath := c.status.CurrentRecordPath
		c.status.CurrentRecordPath = payload.NewOutputPath
		c.status.RecordingActive = true
		c.status.Error = ""
		currStatus := c.status
		statusCB := c.onStatus
		waiter := c.splitWaiter
		if waiter != nil {
			c.splitWaiter = nil
		}
		closedCB := c.onChunkClosed
		c.mu.Unlock()

		if prevStatus != currStatus && statusCB != nil {
			statusCB(currStatus)
		}
		if waiter != nil {
			select {
			case waiter <- prevPath:
			default:
			}
		}
		if prevPath != "" && closedCB != nil {
			closedCB(prevPath)
		}
	}
}

// StartRecord sends an OBS StartRecord request and verifies the request status.
func (c *Client) StartRecord(ctx context.Context) error {
	resp, err := c.sendRequest(ctx, "StartRecord", nil)
	if err != nil {
		return fmt.Errorf("send StartRecord: %w", err)
	}
	if !resp.RequestStatus.Result {
		return fmt.Errorf("OBS StartRecord failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	return nil
}

// SplitRecordFile requests OBS to finalize the current recording chunk and start a new file.
// It waits up to 15 seconds for RecordFileChanged and returns the previous chunk path.
func (c *Client) SplitRecordFile(ctx context.Context) (string, error) {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	st := c.Status()
	if !st.Connected {
		return "", errors.New("OBS is not connected")
	}
	if !st.RecordingActive {
		return "", errors.New("OBS recording is not active")
	}

	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	waiter := make(chan string, 1)
	c.mu.Lock()
	c.splitWaiter = waiter
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.splitWaiter == waiter {
			c.splitWaiter = nil
		}
		c.mu.Unlock()
	}()

	resp, err := c.sendRequest(waitCtx, "SplitRecordFile", nil)
	if err != nil {
		return "", fmt.Errorf("send SplitRecordFile: %w", err)
	}
	if !resp.RequestStatus.Result {
		return "", fmt.Errorf("OBS SplitRecordFile failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}

	select {
	case closedPath := <-waiter:
		return closedPath, nil
	case <-waitCtx.Done():
		return "", fmt.Errorf("timed out waiting for OBS RecordFileChanged: %w", waitCtx.Err())
	}
}

func (c *Client) sendRequest(ctx context.Context, reqType string, data map[string]any) (requestResponseData, error) {
	c.mu.Lock()
	conn := c.conn
	if conn == nil {
		c.mu.Unlock()
		return requestResponseData{}, errors.New("OBS WebSocket is not connected")
	}
	reqID := fmt.Sprintf("req-%d", c.reqSeq.Add(1))
	ch := make(chan requestResponseData, 1)
	c.pendingReqs[reqID] = ch
	c.mu.Unlock()

	cleanup := func() {
		c.mu.Lock()
		delete(c.pendingReqs, reqID)
		c.mu.Unlock()
	}

	c.writeMu.Lock()
	err := conn.WriteJSON(map[string]any{
		"op": opRequest,
		"d": requestData{
			RequestType: reqType,
			RequestID:   reqID,
			RequestData: data,
		},
	})
	c.writeMu.Unlock()
	if err != nil {
		cleanup()
		return requestResponseData{}, fmt.Errorf("send OBS request %s: %w", reqType, err)
	}

	select {
	case <-ctx.Done():
		cleanup()
		return requestResponseData{}, ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			return requestResponseData{}, errors.New("OBS connection closed while awaiting response")
		}
		return resp, nil
	}
}

// parentDir extracts the directory component of either POSIX or Windows paths.
func parentDir(p string) string {
	if p == "" {
		return ""
	}
	if d := filepath.Dir(p); d != "" && d != "." {
		return d
	}
	if idx := strings.LastIndex(p, `\`); idx > 0 {
		if idx == 2 && p[1] == ':' {
			return p[:3]
		}
		return p[:idx]
	}
	return ""
}

// computeOBSAuth computes the OBS WebSocket v5 auth string:
// base64(sha256(base64(sha256(password + salt)) + challenge))
func computeOBSAuth(password, salt, challenge string) string {
	secretHash := sha256.Sum256([]byte(password + salt))
	secretB64 := base64.StdEncoding.EncodeToString(secretHash[:])
	authHash := sha256.Sum256([]byte(secretB64 + challenge))
	return base64.StdEncoding.EncodeToString(authHash[:])
}
