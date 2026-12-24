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
	"slices"
	"sort"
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

	// EventSubscriptionConfig (1 << 1) covers CurrentProfileChanged.
	eventSubscriptionConfig = 1 << 1
	// EventSubscriptionInputs (1 << 3) covers InputCreated, InputRemoved, InputNameChanged.
	eventSubscriptionInputs = 1 << 3
	// EventSubscriptionOutputs (1 << 6) covers RecordStateChanged and RecordFileChanged.
	eventSubscriptionOutputs = 1 << 6
)

// Status describes the live state of OBS and its continuous recording output.
type Status struct {
	Connected         bool     `json:"connected"`
	RecordingActive   bool     `json:"recording_active"`
	OBSVersion        string   `json:"obs_version,omitempty"`
	InputSources      []string `json:"-"`
	RecordDirectory   string   `json:"-"`
	CurrentRecordPath string   `json:"-"`
	ProfileChecked    bool     `json:"-"`
	SplitConfigOK     bool     `json:"-"`
	ConfigWarning     string   `json:"-"`
	Error             string   `json:"error,omitempty"`
}

func statusEqual(a, b Status) bool {
	return a.Connected == b.Connected &&
		a.RecordingActive == b.RecordingActive &&
		a.OBSVersion == b.OBSVersion &&
		a.RecordDirectory == b.RecordDirectory &&
		a.CurrentRecordPath == b.CurrentRecordPath &&
		a.ProfileChecked == b.ProfileChecked &&
		a.SplitConfigOK == b.SplitConfigOK &&
		a.ConfigWarning == b.ConfigWarning &&
		a.Error == b.Error &&
		slices.Equal(a.InputSources, b.InputSources)
}

func cloneStatus(s Status) Status {
	if s.InputSources != nil {
		s.InputSources = append([]string(nil), s.InputSources...)
	}
	return s
}

// Client maintains a persistent OBS WebSocket v5 connection.
// It auto-detects OBS's recording directory, tracks active recording files across
// SplitRecordFile / RecordFileChanged rollovers, optionally keeps recording active
// (auto-starting on connect, auto-restarting after stop, and auto-resuming from pause),
// checks active profile DVR settings for drift, and notifies listeners when a recording chunk closes.
type Client struct {
	url      string
	password string
	logger   *slog.Logger

	saveMu sync.Mutex

	mu                  sync.RWMutex
	conn                *websocket.Conn
	writeMu             sync.Mutex
	status              Status
	autoStartRecording  bool
	targetChunkMinutes  int
	recordCheckInterval time.Duration
	recordRestartDelay  time.Duration
	recordRetryBase     time.Duration
	recordWake          chan struct{}
	pendingReqs         map[string]chan requestResponseData
	splitWaiter         chan string
	onStatus            func(Status)
	onRecordDir         func(string)
	onChunkClosed       func(string)
	reqSeq              atomic.Uint64
}

// NewClient constructs an OBS WebSocket v5 client. Call Run(ctx) in a goroutine to connect.
func NewClient(wsURL, password string, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		url:                wsURL,
		password:           password,
		logger:             logger,
		targetChunkMinutes: 5,
		recordWake:         make(chan struct{}, 1),
		pendingReqs:        make(map[string]chan requestResponseData),
	}
}

// SetAutoStartRecording configures whether the client keeps recording active
// (auto-starting on connect, auto-restarting after stop, and auto-resuming from pause).
func (c *Client) SetAutoStartRecording(enabled bool) {
	c.mu.Lock()
	c.autoStartRecording = enabled
	c.mu.Unlock()
}

func (c *Client) isAutoStartRecording() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.autoStartRecording
}

func (c *Client) getRecordCheckInterval() time.Duration {
	c.mu.RLock()
	d := c.recordCheckInterval
	c.mu.RUnlock()
	if d <= 0 {
		return 15 * time.Second
	}
	return d
}

func (c *Client) getRecordRestartDelay() time.Duration {
	c.mu.RLock()
	d := c.recordRestartDelay
	c.mu.RUnlock()
	if d <= 0 {
		return 3 * time.Second
	}
	return d
}

func (c *Client) getRecordRetryBase() time.Duration {
	c.mu.RLock()
	d := c.recordRetryBase
	c.mu.RUnlock()
	if d <= 0 {
		return 5 * time.Second
	}
	return d
}

func (c *Client) wakeRecordWatchdog() {
	if !c.isAutoStartRecording() || c.recordWake == nil {
		return
	}
	select {
	case c.recordWake <- struct{}{}:
	default:
	}
}

// SetTargetChunkMinutes configures the target recording split interval checked against the OBS profile.
func (c *Client) SetTargetChunkMinutes(mins int) {
	if mins <= 0 {
		mins = 5
	}
	c.mu.Lock()
	c.targetChunkMinutes = mins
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
	return cloneStatus(c.status)
}

func (c *Client) updateStatus(mutate func(*Status)) {
	c.mu.Lock()
	prev := cloneStatus(c.status)
	mutate(&c.status)
	curr := cloneStatus(c.status)
	cb := c.onStatus
	c.mu.Unlock()

	if !statusEqual(prev, curr) && cb != nil {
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

func (c *Client) dialAndIdentify(ctx context.Context) (*websocket.Conn, helloData, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.DialContext(ctx, c.url, nil)
	if err != nil {
		return nil, helloData{}, fmt.Errorf("cannot reach OBS at %s: %w", c.url, err)
	}

	cleanup := func() {
		_ = conn.Close()
	}

	// Step 1: Read Hello (op 0).
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var env wsEnvelope
	if err := conn.ReadJSON(&env); err != nil {
		cleanup()
		return nil, helloData{}, fmt.Errorf("read OBS hello: %w", err)
	}
	if env.Op != opHello {
		cleanup()
		return nil, helloData{}, fmt.Errorf("expected OBS Hello (op 0), got op %d", env.Op)
	}
	var hello helloData
	if err := json.Unmarshal(env.D, &hello); err != nil {
		cleanup()
		return nil, helloData{}, fmt.Errorf("parse OBS hello: %w", err)
	}

	// Step 2: Send Identify (op 1).
	ident := identifyData{
		RPCVersion:         1,
		EventSubscriptions: eventSubscriptionOutputs | eventSubscriptionConfig | eventSubscriptionInputs,
	}
	if hello.Authentication != nil {
		if c.password == "" {
			cleanup()
			return nil, helloData{}, errors.New("OBS WebSocket requires a password (set obs_ws_password / OBS_WS_PASSWORD)")
		}
		ident.Authentication = computeOBSAuth(c.password, hello.Authentication.Salt, hello.Authentication.Challenge)
	}
	if err := conn.WriteJSON(map[string]any{"op": opIdentify, "d": ident}); err != nil {
		cleanup()
		return nil, helloData{}, fmt.Errorf("send OBS identify: %w", err)
	}

	// Step 3: Read Identified (op 2).
	if err := conn.ReadJSON(&env); err != nil {
		cleanup()
		return nil, helloData{}, fmt.Errorf("read OBS identified (check password): %w", err)
	}
	if env.Op != opIdentified {
		cleanup()
		return nil, helloData{}, fmt.Errorf("OBS authentication failed (expected op 2, got op %d)", env.Op)
	}
	_ = conn.SetReadDeadline(time.Time{})

	return conn, hello, nil
}

func (c *Client) detachConn(conn *websocket.Conn) {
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
}

func (c *Client) readLoop(conn *websocket.Conn) error {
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

// ConnectOnce connects and authenticates synchronously to OBS WebSocket v5 for one-shot commands
// such as setup or configure-obs. Call the returned closeFn when finished.
func ConnectOnce(ctx context.Context, wsURL, password string, logger *slog.Logger) (*Client, func(), error) {
	client := NewClient(wsURL, password, logger)
	conn, hello, err := client.dialAndIdentify(ctx)
	if err != nil {
		return nil, nil, err
	}

	client.mu.Lock()
	client.conn = conn
	client.status.Connected = true
	client.status.OBSVersion = hello.OBSWebSocketVersion
	client.mu.Unlock()

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer client.detachConn(conn)
		_ = client.readLoop(conn)
	}()

	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			client.detachConn(conn)
			<-readerDone
		})
	}
	return client, closeFn, nil
}

func (c *Client) connectAndServe(ctx context.Context) error {
	conn, hello, err := c.dialAndIdentify(ctx)
	if err != nil {
		return err
	}
	connCtx, connCancel := context.WithCancel(ctx)
	defer c.detachConn(conn)
	defer connCancel()

	// Close websocket when connection or parent context is canceled.
	go func() {
		<-connCtx.Done()
		_ = conn.Close()
	}()

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	c.logger.Info("Connected to OBS WebSocket", "url", c.url, "obs_ws_version", hello.OBSWebSocketVersion)
	c.updateStatus(func(s *Status) {
		s.Connected = true
		s.OBSVersion = hello.OBSWebSocketVersion
		s.ProfileChecked = false
		s.SplitConfigOK = false
		s.ConfigWarning = ""
		s.Error = ""
	})

	// Query initial state and run recording watchdog for the lifetime of this connection.
	go c.runConnectedTasks(connCtx)

	return c.readLoop(conn)
}

func (c *Client) runConnectedTasks(ctx context.Context) {
	needRetry := c.syncInitialState(ctx)
	c.watchRecording(ctx, needRetry)
}

func (c *Client) syncInitialState(ctx context.Context) (needRetry bool) {
	autoStart := c.isAutoStartRecording()
	gotStatus := false
	outputActive := false
	outputPaused := false

	// 1. Recording status.
	statusCtx, statusCancel := context.WithTimeout(ctx, 5*time.Second)
	active, paused, outputPath, err := c.getRecordState(statusCtx)
	statusCancel()
	if err != nil {
		c.logger.Warn("GetRecordStatus failed", "err", err)
		if strings.Contains(err.Error(), "OBS GetRecordStatus failed") {
			c.updateStatus(func(s *Status) {
				s.RecordingActive = false
				s.CurrentRecordPath = ""
				s.Error = err.Error()
			})
		}
		if autoStart {
			needRetry = true
		}
	} else {
		gotStatus = true
		outputActive = active
		outputPaused = paused
		c.updateStatus(func(s *Status) {
			s.RecordingActive = active && !paused
			if active {
				s.CurrentRecordPath = outputPath
			} else {
				s.CurrentRecordPath = ""
			}
			s.Error = ""
		})
		if outputPath != "" {
			c.setRecordDirectory(parentDir(outputPath))
		}
	}

	// 2. Recording output directory.
	dirCtx, dirCancel := context.WithTimeout(ctx, 5*time.Second)
	c.refreshRecordDirectory(dirCtx)
	dirCancel()

	// 3. Auto-start or auto-resume recording when configured and not actively recording.
	if autoStart {
		if !gotStatus {
			needRetry = true
		} else if outputActive && outputPaused {
			c.logger.Info("OBS recording is paused; auto-resuming recording")
			resumeCtx, resumeCancel := context.WithTimeout(ctx, 5*time.Second)
			if err := c.ResumeRecord(resumeCtx); err != nil {
				c.logger.Warn("Auto-resume OBS recording failed", "err", err)
				c.updateStatus(func(s *Status) {
					s.Error = err.Error()
				})
				needRetry = true
			}
			resumeCancel()
		} else if !outputActive {
			c.logger.Info("OBS recording is not active; auto-starting recording")
			startCtx, startCancel := context.WithTimeout(ctx, 5*time.Second)
			if err := c.StartRecord(startCtx); err != nil {
				c.logger.Warn("Auto-start OBS recording failed", "err", err)
				c.updateStatus(func(s *Status) {
					s.Error = err.Error()
				})
				needRetry = true
			}
			startCancel()
		}
	}

	// 4 & 5. Inspect active OBS profile and input sources asynchronously so slow metadata RPCs
	// do not delay the recording watchdog.
	go func() {
		profCtx, profCancel := context.WithTimeout(ctx, 5*time.Second)
		c.refreshProfileConfig(profCtx)
		profCancel()

		inpCtx, inpCancel := context.WithTimeout(ctx, 5*time.Second)
		c.refreshInputSources(inpCtx)
		inpCancel()
	}()

	return needRetry
}

func (c *Client) watchRecording(ctx context.Context, initialRetry bool) {
	ticker := time.NewTicker(c.getRecordCheckInterval())
	defer ticker.Stop()

	baseBackoff := c.getRecordRetryBase()
	maxBackoff := 6 * baseBackoff
	backoff := baseBackoff

	var (
		retryTimer *time.Timer
		retryCh    <-chan time.Time
	)
	stopRetry := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer = nil
		}
		retryCh = nil
		backoff = baseBackoff
	}
	scheduleRetry := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer.Reset(backoff)
		} else {
			retryTimer = time.NewTimer(backoff)
		}
		retryCh = retryTimer.C
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
	defer stopRetry()

	if initialRetry {
		scheduleRetry()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.recordWake:
			delay := c.getRecordRestartDelay()
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			// Drain any extra wake signals coalesced during the debounce delay.
			select {
			case <-c.recordWake:
			default:
			}
			if c.reconcileRecording(ctx) {
				stopRetry()
			} else {
				scheduleRetry()
			}
		case <-retryCh:
			retryCh = nil
			if c.reconcileRecording(ctx) {
				stopRetry()
			} else {
				scheduleRetry()
			}
		case <-ticker.C:
			if c.reconcileRecording(ctx) {
				stopRetry()
			} else if retryCh == nil {
				scheduleRetry()
			}
		}
	}
}

func (c *Client) reconcileRecording(ctx context.Context) bool {
	statusCtx, statusCancel := context.WithTimeout(ctx, 5*time.Second)
	active, paused, outputPath, err := c.getRecordState(statusCtx)
	statusCancel()
	if err != nil {
		if ctx.Err() != nil {
			return true
		}
		c.logger.Warn("Periodic OBS GetRecordStatus check failed", "err", err)
		return !c.isAutoStartRecording()
	}

	if active && !paused {
		if outputPath != "" {
			c.setRecordDirectory(parentDir(outputPath))
		}
		c.updateStatus(func(s *Status) {
			s.RecordingActive = true
			if outputPath != "" {
				s.CurrentRecordPath = outputPath
			}
			s.Error = ""
		})
		return true
	}

	if active && paused {
		c.updateStatus(func(s *Status) {
			s.RecordingActive = false
			if outputPath != "" {
				s.CurrentRecordPath = outputPath
			}
		})
		if !c.isAutoStartRecording() {
			return true
		}
		c.logger.Info("OBS recording is paused; auto-resuming recording")
		resumeCtx, resumeCancel := context.WithTimeout(ctx, 5*time.Second)
		err := c.ResumeRecord(resumeCtx)
		resumeCancel()
		if err != nil {
			c.logger.Warn("Auto-resume OBS recording failed", "err", err)
			c.updateStatus(func(s *Status) {
				s.Error = err.Error()
			})
			return false
		}
		c.updateStatus(func(s *Status) {
			s.Error = ""
		})
		return true
	}

	// Recording is stopped (!active). Finalize previous chunk if we hadn't observed the stop event.
	var (
		prevStatus Status
		currStatus Status
		statusCB   func(Status)
		closedPath string
		closedCB   func(string)
	)
	c.mu.Lock()
	prevStatus = cloneStatus(c.status)
	if c.status.RecordingActive && c.status.CurrentRecordPath != "" {
		closedPath = c.status.CurrentRecordPath
		closedCB = c.onChunkClosed
	}
	c.status.RecordingActive = false
	c.status.CurrentRecordPath = ""
	currStatus = cloneStatus(c.status)
	statusCB = c.onStatus
	c.mu.Unlock()

	if !statusEqual(prevStatus, currStatus) && statusCB != nil {
		statusCB(currStatus)
	}
	if closedPath != "" && closedCB != nil {
		closedCB(closedPath)
	}

	if !c.isAutoStartRecording() {
		return true
	}

	c.logger.Info("OBS recording is not active; auto-starting recording")
	startCtx, startCancel := context.WithTimeout(ctx, 5*time.Second)
	err = c.StartRecord(startCtx)
	startCancel()
	if err != nil {
		c.logger.Warn("Auto-start OBS recording failed", "err", err)
		c.updateStatus(func(s *Status) {
			s.Error = err.Error()
		})
		return false
	}
	c.updateStatus(func(s *Status) {
		s.Error = ""
	})
	return true
}

func (c *Client) refreshInputSources(ctx context.Context) {
	sources, err := c.GetInputList(ctx)
	if err != nil {
		c.logger.Debug("GetInputList failed", "err", err)
		return
	}
	c.updateStatus(func(s *Status) {
		s.InputSources = sources
	})
}

func (c *Client) refreshRecordDirectory(ctx context.Context) {
	if resp, err := c.sendRequest(ctx, "GetRecordDirectory", nil); err != nil {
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

func (c *Client) refreshProfileConfig(ctx context.Context) {
	c.mu.RLock()
	targetMins := c.targetChunkMinutes
	c.mu.RUnlock()

	report, err := c.InspectDVRProfile(ctx, targetMins, "")
	if err != nil {
		c.logger.Debug("OBS profile inspection skipped", "err", err)
		return
	}
	warning := report.WarningSummary()
	if warning != "" {
		c.logger.Warn("OBS profile DVR configuration issue detected",
			"profile", report.ProfileName,
			"warning", warning,
		)
	}
	c.updateStatus(func(s *Status) {
		s.ProfileChecked = true
		s.SplitConfigOK = report.SplitConfigOK
		s.ConfigWarning = warning
	})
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
	case "CurrentProfileChanged":
		c.logger.Info("OBS CurrentProfileChanged; re-checking DVR profile settings")
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c.refreshRecordDirectory(ctx)
			c.refreshProfileConfig(ctx)
			c.wakeRecordWatchdog()
		}()

	case "InputCreated", "InputRemoved", "InputNameChanged":
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c.refreshInputSources(ctx)
		}()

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
			closedPath      string
			statusCB        func(Status)
			closedCB        func(string)
			prevStatus      Status
			currStatus      Status
			becameRecording bool
		)
		isStopping := payload.OutputState == "OBS_WEBSOCKET_OUTPUT_STOPPING"
		isStarting := payload.OutputState == "OBS_WEBSOCKET_OUTPUT_STARTING"
		isPaused := payload.OutputState == "OBS_WEBSOCKET_OUTPUT_PAUSED"
		effectiveActive := payload.OutputActive && !isPaused

		c.mu.Lock()
		prevStatus = cloneStatus(c.status)
		prevPath := c.status.CurrentRecordPath
		becameRecording = effectiveActive && !prevStatus.RecordingActive
		c.status.RecordingActive = effectiveActive
		if effectiveActive {
			c.status.Error = ""
			if payload.OutputPath != "" {
				c.status.CurrentRecordPath = payload.OutputPath
			}
		} else if !payload.OutputActive && !isStopping && !isStarting && !isPaused {
			closedPath = payload.OutputPath
			if closedPath == "" {
				closedPath = prevPath
			}
			c.status.CurrentRecordPath = ""
			closedCB = c.onChunkClosed
		}
		currStatus = cloneStatus(c.status)
		statusCB = c.onStatus
		c.mu.Unlock()

		if !statusEqual(prevStatus, currStatus) && statusCB != nil {
			statusCB(currStatus)
		}
		if closedPath != "" && closedCB != nil {
			closedCB(closedPath)
		}
		if isPaused || (!payload.OutputActive && !isStopping && !isStarting) {
			c.wakeRecordWatchdog()
		}
		if becameRecording {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				c.refreshProfileConfig(ctx)
			}()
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
		prevStatus := cloneStatus(c.status)
		prevPath := c.status.CurrentRecordPath
		c.status.CurrentRecordPath = payload.NewOutputPath
		c.status.RecordingActive = true
		c.status.Error = ""
		currStatus := cloneStatus(c.status)
		statusCB := c.onStatus
		waiter := c.splitWaiter
		if waiter != nil {
			c.splitWaiter = nil
		}
		closedCB := c.onChunkClosed
		c.mu.Unlock()

		if !statusEqual(prevStatus, currStatus) && statusCB != nil {
			statusCB(currStatus)
		}
		if prevPath != "" && closedCB != nil {
			closedCB(prevPath)
		}
		if waiter != nil {
			select {
			case waiter <- prevPath:
			default:
			}
		}
	}
}

// GetRecordStatus queries OBS for whether recording is active and its current output path.
func (c *Client) GetRecordStatus(ctx context.Context) (bool, string, error) {
	active, _, outputPath, err := c.getRecordState(ctx)
	return active, outputPath, err
}

func (c *Client) getRecordState(ctx context.Context) (bool, bool, string, error) {
	resp, err := c.sendRequest(ctx, "GetRecordStatus", nil)
	if err != nil {
		return false, false, "", fmt.Errorf("send GetRecordStatus: %w", err)
	}
	if !resp.RequestStatus.Result {
		return false, false, "", fmt.Errorf("OBS GetRecordStatus failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	var payload struct {
		OutputActive bool   `json:"outputActive"`
		OutputPaused bool   `json:"outputPaused"`
		OutputPath   string `json:"outputPath"`
	}
	if err := json.Unmarshal(resp.ResponseData, &payload); err != nil {
		return false, false, "", fmt.Errorf("parse GetRecordStatus response: %w", err)
	}
	return payload.OutputActive, payload.OutputPaused, payload.OutputPath, nil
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

// ResumeRecord sends an OBS ResumeRecord request and verifies the request status.
func (c *Client) ResumeRecord(ctx context.Context) error {
	resp, err := c.sendRequest(ctx, "ResumeRecord", nil)
	if err != nil {
		return fmt.Errorf("send ResumeRecord: %w", err)
	}
	if !resp.RequestStatus.Result {
		return fmt.Errorf("OBS ResumeRecord failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	return nil
}

// StopRecord sends an OBS StopRecord request and returns the finalized output path if provided.
func (c *Client) StopRecord(ctx context.Context) (string, error) {
	resp, err := c.sendRequest(ctx, "StopRecord", nil)
	if err != nil {
		return "", fmt.Errorf("send StopRecord: %w", err)
	}
	if !resp.RequestStatus.Result {
		return "", fmt.Errorf("OBS StopRecord failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	var payload struct {
		OutputPath string `json:"outputPath"`
	}
	_ = json.Unmarshal(resp.ResponseData, &payload)
	return payload.OutputPath, nil
}

// GetProfileList returns the active OBS profile name and the list of available profiles.
func (c *Client) GetProfileList(ctx context.Context) (string, []string, error) {
	resp, err := c.sendRequest(ctx, "GetProfileList", nil)
	if err != nil {
		return "", nil, fmt.Errorf("send GetProfileList: %w", err)
	}
	if !resp.RequestStatus.Result {
		return "", nil, fmt.Errorf("OBS GetProfileList failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	var payload struct {
		CurrentProfileName string   `json:"currentProfileName"`
		Profiles           []string `json:"profiles"`
	}
	if err := json.Unmarshal(resp.ResponseData, &payload); err != nil {
		return "", nil, fmt.Errorf("parse GetProfileList response: %w", err)
	}
	return payload.CurrentProfileName, payload.Profiles, nil
}

// GetProfileParameter retrieves a parameter from OBS's active profile.
// It returns the effective value (parameterValue if non-nil, else defaultParameterValue) and default value.
func (c *Client) GetProfileParameter(ctx context.Context, category, name string) (string, string, error) {
	resp, err := c.sendRequest(ctx, "GetProfileParameter", map[string]any{
		"parameterCategory": category,
		"parameterName":     name,
	})
	if err != nil {
		return "", "", fmt.Errorf("send GetProfileParameter(%s/%s): %w", category, name, err)
	}
	if !resp.RequestStatus.Result {
		return "", "", fmt.Errorf("OBS GetProfileParameter(%s/%s) failed (code %d): %s", category, name, resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	var payload struct {
		ParameterValue        *string `json:"parameterValue"`
		DefaultParameterValue *string `json:"defaultParameterValue"`
	}
	if err := json.Unmarshal(resp.ResponseData, &payload); err != nil {
		return "", "", fmt.Errorf("parse GetProfileParameter(%s/%s): %w", category, name, err)
	}
	var defVal string
	if payload.DefaultParameterValue != nil {
		defVal = *payload.DefaultParameterValue
	}
	if payload.ParameterValue != nil {
		return *payload.ParameterValue, defVal, nil
	}
	return defVal, defVal, nil
}

// SetProfileParameter writes a string parameter into OBS's active profile configuration.
func (c *Client) SetProfileParameter(ctx context.Context, category, name, value string) error {
	resp, err := c.sendRequest(ctx, "SetProfileParameter", map[string]any{
		"parameterCategory": category,
		"parameterName":     name,
		"parameterValue":    value,
	})
	if err != nil {
		return fmt.Errorf("send SetProfileParameter(%s/%s): %w", category, name, err)
	}
	if !resp.RequestStatus.Result {
		return fmt.Errorf("OBS SetProfileParameter(%s/%s) failed (code %d): %s", category, name, resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	return nil
}

// SetRecordDirectory updates OBS's recording directory, falling back to AdvOut/RecFilePath
// on older OBS WebSocket versions without SetRecordDirectory support.
func (c *Client) SetRecordDirectory(ctx context.Context, dir string) error {
	resp, err := c.sendRequest(ctx, "SetRecordDirectory", map[string]any{
		"recordDirectory": dir,
	})
	if err == nil && resp.RequestStatus.Result {
		return nil
	}
	return c.SetProfileParameter(ctx, "AdvOut", "RecFilePath", dir)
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

// GetInputList returns the sorted, deduplicated list of OBS input source names.
func (c *Client) GetInputList(ctx context.Context) ([]string, error) {
	resp, err := c.sendRequest(ctx, "GetInputList", nil)
	if err != nil {
		return nil, err
	}
	if !resp.RequestStatus.Result {
		return nil, fmt.Errorf("OBS GetInputList failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	var payload struct {
		Inputs []struct {
			InputName string `json:"inputName"`
		} `json:"inputs"`
	}
	if err := json.Unmarshal(resp.ResponseData, &payload); err != nil {
		return nil, fmt.Errorf("decode GetInputList response: %w", err)
	}
	seen := make(map[string]struct{}, len(payload.Inputs))
	out := make([]string, 0, len(payload.Inputs))
	for _, in := range payload.Inputs {
		name := strings.TrimSpace(in.InputName)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// GetSourceScreenshot captures a lossless PNG snapshot directly from the named OBS source
// (independent of stream layout, overlays, or canvas scaling).
func (c *Client) GetSourceScreenshot(ctx context.Context, sourceName string, width, height int) ([]byte, error) {
	name := strings.TrimSpace(sourceName)
	if name == "" {
		return nil, errors.New("OBS source name is required")
	}
	reqData := map[string]any{
		"sourceName":  name,
		"imageFormat": "png",
	}
	if width > 0 {
		reqData["imageWidth"] = width
	}
	if height > 0 {
		reqData["imageHeight"] = height
	}
	resp, err := c.sendRequest(ctx, "GetSourceScreenshot", reqData)
	if err != nil {
		return nil, err
	}
	if !resp.RequestStatus.Result {
		return nil, fmt.Errorf("OBS GetSourceScreenshot failed (code %d): %s", resp.RequestStatus.Code, resp.RequestStatus.Comment)
	}
	var payload struct {
		ImageData string `json:"imageData"`
	}
	if err := json.Unmarshal(resp.ResponseData, &payload); err != nil {
		return nil, fmt.Errorf("decode GetSourceScreenshot response: %w", err)
	}
	raw := strings.TrimSpace(payload.ImageData)
	if idx := strings.Index(raw, ","); idx >= 0 && strings.HasPrefix(raw, "data:") {
		raw = raw[idx+1:]
	}
	imgBytes, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("decode source screenshot base64: %w", err)
	}
	return imgBytes, nil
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
