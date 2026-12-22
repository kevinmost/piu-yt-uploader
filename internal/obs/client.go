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

	// EventSubscriptionOutputs (1 << 6) covers ReplayBufferStateChanged and ReplayBufferSaved.
	eventSubscriptionOutputs = 1 << 6
)

// Status describes the live read-only state of OBS and its Replay Buffer.
type Status struct {
	Connected          bool   `json:"connected"`
	ReplayBufferActive bool   `json:"replay_buffer_active"`
	OBSVersion         string `json:"obs_version,omitempty"`
	RecordDirectory    string `json:"-"`
	Error              string `json:"error,omitempty"`
}

// Client maintains a persistent OBS WebSocket v5 connection.
// It auto-detects OBS's recording directory, listens for physical-button ReplayBufferSaved events,
// and supports serialized SaveReplayBuffer calls when triggered by authorized server commands.
type Client struct {
	url      string
	password string
	logger   *slog.Logger

	saveMu sync.Mutex

	mu            sync.RWMutex
	conn          *websocket.Conn
	writeMu       sync.Mutex
	status        Status
	pendingReqs   map[string]chan requestResponseData
	saveWaiter    chan string
	onStatus      func(Status)
	onRecordDir   func(string)
	onReplaySaved func(string)
	reqSeq        atomic.Uint64
}

// NewClient constructs a read-only OBS WebSocket v5 client. Call Run(ctx) in a goroutine to connect.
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

// OnStatusChange registers a callback invoked whenever the OBS connection or Replay Buffer status changes.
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

// OnReplaySaved registers a callback invoked whenever the physical cab button saves a new replay file.
func (c *Client) OnReplaySaved(fn func(string)) {
	c.mu.Lock()
	c.onReplaySaved = fn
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
			s.ReplayBufferActive = false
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

	// Query initial Replay Buffer status and recording directory asynchronously.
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

	// 1. Replay buffer status
	if resp, err := c.sendRequest(reqCtx, "GetReplayBufferStatus", nil); err != nil {
		c.logger.Warn("GetReplayBufferStatus failed", "err", err)
	} else if !resp.RequestStatus.Result {
		c.updateStatus(func(s *Status) {
			s.ReplayBufferActive = false
			if resp.RequestStatus.Comment != "" {
				s.Error = resp.RequestStatus.Comment
			}
		})
	} else {
		var payload struct {
			OutputActive bool `json:"outputActive"`
		}
		if err := json.Unmarshal(resp.ResponseData, &payload); err == nil {
			c.updateStatus(func(s *Status) {
				s.ReplayBufferActive = payload.OutputActive
				s.Error = ""
			})
		}
	}

	// 2. Recording / replay output directory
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
	case "ReplayBufferStateChanged":
		var payload struct {
			OutputActive bool   `json:"outputActive"`
			OutputState  string `json:"outputState"`
		}
		if err := json.Unmarshal(ev.EventData, &payload); err == nil {
			c.logger.Info("OBS ReplayBufferStateChanged", "active", payload.OutputActive, "state", payload.OutputState)
			c.updateStatus(func(s *Status) {
				s.ReplayBufferActive = payload.OutputActive
			})
		}
	case "ReplayBufferSaved":
		var payload struct {
			SavedReplayPath string `json:"savedReplayPath"`
		}
		if err := json.Unmarshal(ev.EventData, &payload); err == nil && payload.SavedReplayPath != "" {
			c.logger.Info("OBS ReplayBufferSaved detected", "path", payload.SavedReplayPath)
			if dir := filepath.Dir(payload.SavedReplayPath); dir != "" && dir != "." {
				c.setRecordDirectory(dir)
			}
			c.mu.Lock()
			waiter := c.saveWaiter
			if waiter != nil {
				c.saveWaiter = nil
			}
			cb := c.onReplaySaved
			c.mu.Unlock()

			if waiter != nil {
				select {
				case waiter <- payload.SavedReplayPath:
				default:
				}
			}
			if cb != nil {
				cb(payload.SavedReplayPath)
			}
		}
	}
}

// SaveReplayBuffer triggers OBS to save the active replay buffer to disk and returns the saved file path.
// Only called when an authorized user in cab.trigger_emails requests a remote save.
func (c *Client) SaveReplayBuffer(ctx context.Context) (string, error) {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	st := c.Status()
	if !st.Connected {
		return "", errors.New("OBS is not connected")
	}
	if !st.ReplayBufferActive {
		return "", errors.New("OBS Replay Buffer is not running")
	}

	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	waiter := make(chan string, 1)
	c.mu.Lock()
	c.saveWaiter = waiter
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.saveWaiter == waiter {
			c.saveWaiter = nil
		}
		c.mu.Unlock()
	}()

	resp, err := c.sendRequest(waitCtx, "SaveReplayBuffer", nil)
	if err != nil {
		return "", fmt.Errorf("send SaveReplayBuffer: %w", err)
	}
	if !resp.RequestStatus.Result {
		return "", fmt.Errorf("OBS SaveReplayBuffer failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}

	select {
	case path := <-waiter:
		return path, nil
	case <-waitCtx.Done():
		return "", fmt.Errorf("timed out waiting for OBS ReplayBufferSaved: %w", waitCtx.Err())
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

// computeOBSAuth computes the OBS WebSocket v5 auth string:
// base64(sha256(base64(sha256(password + salt)) + challenge))
func computeOBSAuth(password, salt, challenge string) string {
	secretHash := sha256.Sum256([]byte(password + salt))
	secretB64 := base64.StdEncoding.EncodeToString(secretHash[:])
	authHash := sha256.Sum256([]byte(secretB64 + challenge))
	return base64.StdEncoding.EncodeToString(authHash[:])
}
