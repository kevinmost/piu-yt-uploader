package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultBackoffMin       = time.Second
	defaultBackoffMax       = 60 * time.Second
	defaultStableAfter      = 30 * time.Second
	defaultHandshakeTimeout = 20 * time.Second
	maxConcurrentRequests   = 64
)

// ClientConfig configures the daemon side of the tunnel. Zero durations use defaults.
type ClientConfig struct {
	ServerURL string // http(s) base URL of the server
	Token     string // per-cab bearer token
	Roots     map[string]Root
	Logger    *slog.Logger
	TLSConfig *tls.Config

	BackoffMin       time.Duration
	BackoffMax       time.Duration
	StableAfter      time.Duration // uptime after which backoff resets
	HandshakeTimeout time.Duration
	PingInterval     time.Duration
	PingTimeout      time.Duration
}

// Client keeps one outbound tunnel open to the server.
type Client struct {
	cfg     ClientConfig
	handler http.Handler
	logger  *slog.Logger
}

// NewClient constructs the daemon side of the tunnel.
func NewClient(cfg ClientConfig) *Client {
	cfg.BackoffMin = durationOr(cfg.BackoffMin, defaultBackoffMin)
	cfg.BackoffMax = max(durationOr(cfg.BackoffMax, defaultBackoffMax), cfg.BackoffMin)
	cfg.StableAfter = durationOr(cfg.StableAfter, defaultStableAfter)
	cfg.HandshakeTimeout = durationOr(cfg.HandshakeTimeout, defaultHandshakeTimeout)
	cfg.PingInterval = durationOr(cfg.PingInterval, defaultPingInterval)
	cfg.PingTimeout = durationOr(cfg.PingTimeout, defaultPingTimeout)
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{cfg: cfg, handler: filesHandler(cfg.Roots), logger: logger}
}

// rejectedError reports a handshake the server answered with something other than an upgrade.
type rejectedError struct{ status int }

func (e *rejectedError) Error() string {
	switch e.status {
	case http.StatusUnauthorized:
		return "server rejected the cab token (HTTP 401)"
	case http.StatusForbidden:
		return "server refused the cab tunnel (HTTP 403)"
	case http.StatusNotFound:
		return "server does not support the cab tunnel (HTTP 404)"
	default:
		return fmt.Sprintf("tunnel handshake HTTP %d", e.status)
	}
}

// retrySlowly reports statuses that quick retries will not fix. They are still retried,
// since the server also answers 401 when its token lookup fails temporarily.
func (e *rejectedError) retrySlowly() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden || e.status == http.StatusNotFound
}

// Run connects and reconnects until ctx is canceled.
func (c *Client) Run(ctx context.Context) {
	endpoint, err := tunnelURL(c.cfg.ServerURL)
	if err != nil {
		c.logger.Error("Cab tunnel disabled", "err", err)
		return
	}
	backoff := c.cfg.BackoffMin
	for ctx.Err() == nil {
		uptime, err := c.connectOnce(ctx, endpoint)
		if ctx.Err() != nil {
			return
		}
		// A short-lived connection does not reset the backoff; otherwise two PCs sharing
		// a token would evict each other in a tight loop.
		if uptime >= c.cfg.StableAfter {
			backoff = c.cfg.BackoffMin
		}
		var rejected *rejectedError
		if errors.As(err, &rejected) && rejected.retrySlowly() {
			backoff = c.cfg.BackoffMax
		}
		wait := backoff/2 + rand.N(backoff/2+1)
		if uptime > 0 {
			c.logger.Info("Cab tunnel disconnected; reconnecting", "uptime", uptime.Round(time.Millisecond), "retry_in", wait)
		} else {
			c.logger.Warn("Cab tunnel connection failed; retrying", "retry_in", wait, "err", err)
		}
		backoff = min(backoff*2, c.cfg.BackoffMax)

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// connectOnce serves one connection until it ends. Uptime is zero if it was never established.
func (c *Client) connectOnce(ctx context.Context, endpoint string) (time.Duration, error) {
	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		TLSClientConfig:  c.cfg.TLSConfig,
		HandshakeTimeout: c.cfg.HandshakeTimeout,
		ReadBufferSize:   4 << 10,
		WriteBufferSize:  maxMessageBytes,
	}
	ws, resp, err := dialer.DialContext(ctx, endpoint, http.Header{"Authorization": {"Bearer " + c.cfg.Token}})
	if err != nil {
		if errors.Is(err, websocket.ErrBadHandshake) && resp != nil {
			return 0, &rejectedError{status: resp.StatusCode}
		}
		return 0, err
	}
	conn := newWSConn(ws)
	defer conn.Close()
	start := time.Now()

	srv := &http.Server{
		Handler:   c.handler,
		Protocols: http2Only(),
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams: maxConcurrentRequests,
			SendPingTimeout:      c.cfg.PingInterval,
			PingTimeout:          c.cfg.PingTimeout,
			WriteByteTimeout:     writeByteTimeout,
		},
		ErrorLog: slog.NewLogLogger(c.logger.Handler(), slog.LevelDebug),
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	// HTTP/2 pings only start after the hub's preface, so bound the wait for it here.
	preface := time.AfterFunc(c.cfg.HandshakeTimeout, func() {
		if !conn.gotData.Load() {
			_ = conn.Close()
		}
	})
	defer preface.Stop()

	c.logger.Info("Cab tunnel connected")
	err = srv.Serve(newOneConnListener(conn))
	_ = srv.Close()
	return max(time.Since(start), 1), err
}

func tunnelURL(serverURL string) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(serverURL), "/"))
	if err != nil {
		return "", fmt.Errorf("parse server URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("server URL must be http or https, got scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("server URL has no host")
	}
	return u.JoinPath(Path).String(), nil
}
