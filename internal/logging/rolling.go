package logging

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	// DefaultMaxBytes is the default maximum size of an active daemon log file before rotation (10 MiB).
	DefaultMaxBytes int64 = 10 * 1024 * 1024
	// DefaultMaxBackups is the default number of rotated backup log files retained (e.g. daemon.log.1..3).
	DefaultMaxBackups = 3
)

// RollingWriter is a pure-Go, thread-safe, size-rotating file writer.
type RollingWriter struct {
	path       string
	maxBytes   int64
	maxBackups int

	mu      sync.Mutex
	file    *os.File
	curSize int64
	closed  bool
}

// NewRollingWriter opens or creates a size-rotating log file at path, creating parent directories automatically.
// When writes would exceed maxBytes, the active file is rotated to path.1..path.<maxBackups>.
func NewRollingWriter(path string, maxBytes int64, maxBackups int) (*RollingWriter, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("log path is empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if maxBackups < 0 {
		maxBackups = DefaultMaxBackups
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create log dir %q: %w", dir, err)
		}
	}

	w := &RollingWriter{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
	}
	if err := w.openExistingOrNew(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *RollingWriter) openExistingOrNew() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open log file %q: %w", w.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat log file %q: %w", w.path, err)
	}
	w.file = f
	w.curSize = info.Size()
	return nil
}

// Write appends p to the active log file, rotating beforehand if the write would exceed maxBytes.
func (w *RollingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		if err := w.openExistingOrNew(); err != nil {
			return 0, err
		}
	}
	if w.curSize > 0 && w.curSize+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.curSize += int64(n)
	return n, err
}

// Close flushes and closes the underlying log file.
func (w *RollingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *RollingWriter) rotateLocked() error {
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			return fmt.Errorf("close active log file before rotate: %w", err)
		}
		w.file = nil
	}

	if w.maxBackups == 0 {
		if err := os.Remove(w.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove active log file %q: %w", w.path, err)
		}
	} else {
		oldest := w.backupPath(w.maxBackups)
		if err := os.Remove(oldest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove oldest backup %q: %w", oldest, err)
		}
		for i := w.maxBackups - 1; i >= 1; i-- {
			src := w.backupPath(i)
			dst := w.backupPath(i + 1)
			if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
				continue
			}
			_ = os.Remove(dst)
			if err := os.Rename(src, dst); err != nil {
				return fmt.Errorf("rotate %q -> %q: %w", src, dst, err)
			}
		}
		if _, err := os.Stat(w.path); err == nil {
			dst := w.backupPath(1)
			_ = os.Remove(dst)
			if err := os.Rename(w.path, dst); err != nil {
				return fmt.Errorf("rotate %q -> %q: %w", w.path, dst, err)
			}
		}
	}

	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("reopen log file %q after rotate: %w", w.path, err)
	}
	w.file = f
	w.curSize = 0
	return nil
}

func (w *RollingWriter) backupPath(index int) string {
	return w.path + "." + strconv.Itoa(index)
}

// NewDaemonLogger returns a structured text logger for the Windows Cab Daemon.
// When logPath is non-empty, log entries are teed to both os.Stdout and a RollingWriter (10 MiB, 3 backups)
// so headless runs under conhost.exe --headless persist logs to disk while interactive runs also see stdout.
// The returned io.Closer is always non-nil when err is nil.
func NewDaemonLogger(logPath string, level slog.Level) (*slog.Logger, io.Closer, error) {
	logPath = strings.TrimSpace(logPath)
	opts := &slog.HandlerOptions{Level: level}
	if logPath == "" {
		return slog.New(slog.NewTextHandler(os.Stdout, opts)), nopCloser{}, nil
	}

	rw, err := NewRollingWriter(logPath, DefaultMaxBytes, DefaultMaxBackups)
	if err != nil {
		return nil, nil, err
	}
	tw := &daemonTeeWriter{
		stdout: os.Stdout,
		file:   rw,
	}
	return slog.New(slog.NewTextHandler(tw, opts)), rw, nil
}

// daemonTeeWriter writes to both stdout and the rolling file independently so a closed or broken
// stdout handle under headless Windows (conhost.exe --headless) never drops file logs.
type daemonTeeWriter struct {
	stdout io.Writer
	file   io.Writer
}

func (t *daemonTeeWriter) Write(p []byte) (int, error) {
	if t.stdout != nil {
		_, _ = t.stdout.Write(p)
	}
	if t.file != nil {
		return t.file.Write(p)
	}
	return len(p), nil
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }
