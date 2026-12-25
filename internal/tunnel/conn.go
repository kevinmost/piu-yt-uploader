// Package tunnel carries file requests from the server to a cab daemon over one outbound connection.
//
// The daemon dials a WebSocket and then acts as an HTTP/2 server on it; the hub is the HTTP/2 client.
// HTTP/2 supplies multiplexing, per-stream flow control, cancellation, and keepalive pings, so the cab
// needs no inbound port.
package tunnel

import (
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Path is the server route the daemon dials.
const Path = "/daemon/v1/tunnel"

const (
	maxMessageBytes = 32 << 10
	readLimitBytes  = 2 * maxMessageBytes
	closeFrameWait  = 500 * time.Millisecond

	defaultPingInterval = 25 * time.Second
	defaultPingTimeout  = 15 * time.Second
	writeByteTimeout    = 30 * time.Second
)

// wsConn adapts a WebSocket to a net.Conn byte stream.
type wsConn struct {
	ws *websocket.Conn

	readMu  sync.Mutex
	reader  io.Reader
	readErr error
	gotData atomic.Bool

	writeMu sync.Mutex

	deadlineMu    sync.Mutex
	writeDeadline time.Time

	closeOnce sync.Once
	closeErr  error
	done      chan struct{}
}

func newWSConn(ws *websocket.Conn) *wsConn {
	ws.SetReadLimit(readLimitBytes)
	return &wsConn{ws: ws, done: make(chan struct{})}
}

func (c *wsConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for c.readErr == nil {
		if c.reader == nil {
			kind, r, err := c.ws.NextReader()
			if err != nil {
				c.readErr = mapReadError(err)
				break
			}
			if kind != websocket.BinaryMessage {
				c.readErr = errors.New("tunnel: unexpected non-binary message")
				break
			}
			c.reader = r
		}
		n, err := c.reader.Read(p)
		if errors.Is(err, io.EOF) {
			// End of one message, not of the stream.
			c.reader = nil
		} else if err != nil {
			c.readErr = mapReadError(err)
		}
		if n > 0 {
			c.gotData.Store(true)
			return n, nil
		}
	}
	return 0, c.readErr
}

func mapReadError(err error) error {
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		return io.EOF
	}
	return err
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	written := 0
	for written < len(p) {
		chunk := p[written:min(written+maxMessageBytes, len(p))]
		c.deadlineMu.Lock()
		deadline := c.writeDeadline
		c.deadlineMu.Unlock()
		_ = c.ws.SetWriteDeadline(deadline)
		if err := c.ws.WriteMessage(websocket.BinaryMessage, chunk); err != nil {
			return written, err
		}
		written += len(chunk)
	}
	return written, nil
}

// Close sends a best-effort close frame and closes the socket. It is safe to call concurrently.
func (c *wsConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.ws.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(closeFrameWait))
		c.closeErr = c.ws.Close()
		close(c.done)
	})
	return c.closeErr
}

func (c *wsConn) LocalAddr() net.Addr  { return c.ws.LocalAddr() }
func (c *wsConn) RemoteAddr() net.Addr { return c.ws.RemoteAddr() }

func (c *wsConn) SetDeadline(t time.Time) error {
	_ = c.SetWriteDeadline(t)
	return c.SetReadDeadline(t)
}

func (c *wsConn) SetReadDeadline(t time.Time) error { return c.ws.SetReadDeadline(t) }

// SetWriteDeadline applies to subsequent messages. As with any WebSocket, an expired
// deadline leaves the connection unusable.
func (c *wsConn) SetWriteDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.writeDeadline = t
	c.deadlineMu.Unlock()
	return nil
}

// oneConnListener hands out a single connection, then blocks until that connection closes.
type oneConnListener struct {
	conn      *wsConn
	accepted  atomic.Bool
	closeOnce sync.Once
	closed    chan struct{}
}

func newOneConnListener(c *wsConn) *oneConnListener {
	return &oneConnListener{conn: c, closed: make(chan struct{})}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	if l.accepted.CompareAndSwap(false, true) {
		return l.conn, nil
	}
	select {
	case <-l.conn.done:
	case <-l.closed:
	}
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

func http2Only() *http.Protocols {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	return p
}

func durationOr(v, fallback time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return fallback
}
