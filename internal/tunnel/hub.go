package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var (
	// ErrNotConnected means the cab has no live tunnel on this server instance.
	ErrNotConnected = errors.New("cab tunnel is not connected")
	// ErrFileNotFound means the cab has no such readable file.
	ErrFileNotFound = errors.New("cab file not found")
	// ErrRangeNotSatisfiable means the requested offset is outside the file.
	ErrRangeNotSatisfiable = errors.New("cab file range not satisfiable")
)

// streamBufferBytes bounds memory held per transfer whose reader is slower than the cab.
const streamBufferBytes = 1 << 20

// HubConfig configures the server side of the tunnel. Zero durations use defaults.
type HubConfig struct {
	Logger       *slog.Logger
	PingInterval time.Duration
	PingTimeout  time.Duration
}

// Hub tracks the live tunnel of each cab connected to this server instance.
type Hub struct {
	cfg    HubConfig
	logger *slog.Logger

	mu       sync.Mutex
	sessions map[string]*Session
	closed   bool
}

// Session is one live cab connection.
type Session struct {
	cabID string
	conn  *wsConn
	cc    *http.ClientConn
}

// Done is closed when the connection has ended.
func (s *Session) Done() <-chan struct{} { return s.conn.done }

// Close drops this connection only.
func (s *Session) Close() { _ = s.conn.Close() }

// File is a streamed file or byte range. The caller must Close it.
// Read returns a non-EOF error if the tunnel drops before Length bytes arrive.
type File struct {
	io.ReadCloser
	Offset  int64
	Length  int64
	Size    int64 // total file size
	ModTime time.Time
	ETag    string // changes when the file's size or modification time changes
}

// NewHub constructs an empty Hub.
func NewHub(cfg HubConfig) *Hub {
	cfg.PingInterval = durationOr(cfg.PingInterval, defaultPingInterval)
	cfg.PingTimeout = durationOr(cfg.PingTimeout, defaultPingTimeout)
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Hub{cfg: cfg, logger: logger, sessions: make(map[string]*Session)}
}

// Attach takes ownership of an authenticated WebSocket and makes it the cab's live tunnel,
// replacing any earlier one.
func (h *Hub) Attach(cabID string, ws *websocket.Conn) (*Session, error) {
	conn := newWSConn(ws)
	tr := &http.Transport{
		Protocols:          http2Only(),
		DisableCompression: true,
		HTTP2: &http.HTTP2Config{
			MaxReceiveBufferPerStream: streamBufferBytes,
			SendPingTimeout:           h.cfg.PingInterval,
			PingTimeout:               h.cfg.PingTimeout,
			WriteByteTimeout:          writeByteTimeout,
		},
		DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
	}
	cc, err := tr.NewClientConn(context.Background(), "http", "cab:80")
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("start cab tunnel: %w", err)
	}
	s := &Session{cabID: cabID, conn: conn, cc: cc}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		s.Close()
		return nil, errors.New("tunnel hub is closed")
	}
	previous := h.sessions[cabID]
	h.sessions[cabID] = s
	h.mu.Unlock()

	if previous != nil {
		h.logger.Info("Cab tunnel replaced by a newer connection", "cab_id", cabID)
		go previous.Close()
	}
	go func() {
		<-s.Done()
		h.mu.Lock()
		if h.sessions[cabID] == s {
			delete(h.sessions, cabID)
		}
		h.mu.Unlock()
	}()
	return s, nil
}

func (h *Hub) session(cabID string) *Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[cabID]
	if s == nil || s.cc.Err() != nil {
		return nil
	}
	return s
}

// Connected reports whether the cab has a live tunnel on this instance.
func (h *Hub) Connected(cabID string) bool { return h.session(cabID) != nil }

// Disconnect drops the cab's tunnel, if any. The daemon must authenticate again to reconnect.
func (h *Hub) Disconnect(cabID string) {
	h.mu.Lock()
	s := h.sessions[cabID]
	delete(h.sessions, cabID)
	h.mu.Unlock()
	if s != nil {
		s.Close()
	}
}

// Close drops every tunnel and refuses new ones.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	sessions := h.sessions
	h.sessions = make(map[string]*Session)
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Go(s.Close)
	}
	wg.Wait()
}

// OpenFile streams length bytes of a cab file from offset. length <= 0 reads to the end, and a
// range past the end is shortened to fit. Canceling ctx aborts the transfer, including after return.
func (h *Hub) OpenFile(ctx context.Context, cabID, root, name string, offset, length int64) (*File, error) {
	if !validName(root) || !validName(name) {
		return nil, ErrFileNotFound
	}
	if offset < 0 {
		return nil, ErrRangeNotSatisfiable
	}
	s := h.session(cabID)
	if s == nil {
		return nil, ErrNotConnected
	}

	last := int64(math.MaxInt64) // last requested byte
	if length > 0 && length-1 <= math.MaxInt64-offset {
		last = offset + length - 1
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://cab/files/"+url.PathEscape(root)+"/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	switch {
	case last != math.MaxInt64:
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, last))
	case offset > 0:
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := s.cc.RoundTrip(req)
	if err != nil {
		if ctx.Err() == nil && s.cc.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrNotConnected, err)
		}
		return nil, fmt.Errorf("request cab file: %w", err)
	}
	file, err := fileFromResponse(resp, offset, last)
	if err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return file, nil
}

func fileFromResponse(resp *http.Response, offset, last int64) (*File, error) {
	f := &File{ReadCloser: resp.Body, Offset: offset, Length: resp.ContentLength, ETag: resp.Header.Get("ETag")}
	f.ModTime, _ = http.ParseTime(resp.Header.Get("Last-Modified"))
	switch resp.StatusCode {
	case http.StatusOK:
		f.Size = resp.ContentLength
		if offset > 0 && f.Size == 0 {
			// net/http ignores Range on an empty file.
			return nil, ErrRangeNotSatisfiable
		}
		if offset > 0 || f.Size < 0 || f.Size-1 > last {
			return nil, errors.New("cab ignored the requested file range")
		}
		return f, nil
	case http.StatusPartialContent:
		var start, end int64
		header := resp.Header.Get("Content-Range")
		if _, err := fmt.Sscanf(header, "bytes %d-%d/%d", &start, &end, &f.Size); err != nil ||
			start != offset || end != min(last, f.Size-1) || resp.ContentLength != end-start+1 {
			return nil, fmt.Errorf("cab returned an unexpected file range %q", header)
		}
		return f, nil
	case http.StatusNotFound:
		return nil, ErrFileNotFound
	case http.StatusRequestedRangeNotSatisfiable:
		return nil, ErrRangeNotSatisfiable
	default:
		return nil, fmt.Errorf("cab file request: HTTP %d", resp.StatusCode)
	}
}
