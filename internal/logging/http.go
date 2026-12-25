package logging

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

// HTTPMiddleware wraps an http.Handler with panic recovery and structured request logging.
// It logs 5xx at ERROR, 4xx at WARN, /healthz 2xx at DEBUG, and other 2xx/3xx at INFO,
// while preserving http.Flusher, http.Hijacker, and http.ResponseController Unwrap support.
func HTTPMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		clientIP := extractClientIP(r)
		rw := &statusResponseWriter{
			ResponseWriter: w,
			status:         http.StatusOK,
		}

		var wrapped http.ResponseWriter = rw
		if fl, ok := w.(http.Flusher); ok {
			wrapped = &flusherResponseWriter{
				statusResponseWriter: rw,
				flusher:              fl,
			}
		}

		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(http.ErrAbortHandler)
				}
				if !rw.wroteHeader {
					rw.Header().Set("Content-Type", "application/json; charset=utf-8")
					rw.WriteHeader(http.StatusInternalServerError)
					_, _ = rw.Write([]byte(`{"error":"internal server error"}` + "\n"))
				}
				logger.ErrorContext(r.Context(), "HTTP handler panicked",
					"panic", rec,
					"stack", string(debug.Stack()),
					"method", r.Method,
					"path", r.URL.Path,
					"status", http.StatusInternalServerError,
					"bytes", rw.bytes,
					"duration_ms", time.Since(start).Milliseconds(),
					"client_ip", clientIP,
				)
			}
		}()

		next.ServeHTTP(wrapped, r)

		level := requestLogLevel(r.URL.Path, rw.status)
		logger.Log(r.Context(), level, "HTTP request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"bytes", rw.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"client_ip", clientIP,
		)
	})
}

func requestLogLevel(path string, status int) slog.Level {
	switch {
	case status >= 500:
		return slog.LevelError
	case status >= 400:
		return slog.LevelWarn
	case path == "/healthz" && status >= 200 && status < 300:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

func extractClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first := xff
		if idx := strings.IndexByte(xff, ','); idx >= 0 {
			first = xff[:idx]
		}
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

type statusResponseWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *statusResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Hijack supports WebSocket upgrades, whose libraries type-assert http.Hijacker directly.
func (w *statusResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
		w.wroteHeader = true
	}
	return conn, rw, err
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type flusherResponseWriter struct {
	*statusResponseWriter
	flusher http.Flusher
}

func (f *flusherResponseWriter) Flush() {
	if !f.wroteHeader {
		f.WriteHeader(http.StatusOK)
	}
	f.flusher.Flush()
}
