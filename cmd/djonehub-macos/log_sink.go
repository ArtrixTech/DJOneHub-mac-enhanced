package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultLogMaxBytes = 5 << 20 // 5 MiB per file
	defaultLogBackups  = 2       // keep .1 and .2 (15 MiB total ceiling)
)

// rotatingFileWriter appends log lines to a file and rotates it once it
// exceeds maxBytes so background daemon logs cannot grow unbounded.
type rotatingFileWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	backups  int
	file     *os.File
	size     int64
}

func newRotatingFileWriter(path string, maxBytes int64, backups int) (*rotatingFileWriter, error) {
	if maxBytes <= 0 {
		maxBytes = defaultLogMaxBytes
	}
	if backups < 1 {
		backups = defaultLogBackups
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	w := &rotatingFileWriter{
		path:     path,
		maxBytes: maxBytes,
		backups:  backups,
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *rotatingFileWriter) openLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.size = info.Size()
	return nil
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	if w.size+int64(len(p)) > w.maxBytes && w.size > 0 {
		if err := w.rotateLocked(); err != nil {
			// Rotation failed (e.g. disk full); keep writing to existing handle
			// rather than dropping all logs.
			_ = err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	for i := w.backups; i >= 1; i-- {
		dst := fmt.Sprintf("%s.%d", w.path, i)
		src := w.path
		if i > 1 {
			src = fmt.Sprintf("%s.%d", w.path, i-1)
		}
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, dst)
		}
	}
	return w.openLocked()
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// initBackendLogging configures size-rotated logging for daemon runs (when
// stderr is not a terminal), keeping interactive CLI runs on stderr.
func initBackendLogging(demo bool) func() {
	if demo || os.Getenv("DJONEHUB_LOG_STDOUT") == "1" {
		return func() {}
	}
	if info, err := os.Stderr.Stat(); err == nil && (info.Mode()&os.ModeCharDevice) != 0 {
		return func() {}
	}
	logPath := strings.TrimSpace(os.Getenv("DJONEHUB_LOG_FILE"))
	if logPath == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return func() {}
		}
		logPath = filepath.Join(home, "Library", "Logs", "DJOneHub", "djonehub.log")
	}
	writer, err := newRotatingFileWriter(logPath, defaultLogMaxBytes, defaultLogBackups)
	if err != nil {
		return func() {}
	}
	log.SetOutput(writer)
	return func() {
		log.SetOutput(io.Discard)
		_ = writer.Close()
	}
}

type edgeLogEntry struct {
	lastMsg    string
	lastLogged time.Time
	suppressed int
}

// edgeLogger suppresses repeated identical polling error lines while keeping
// transitions, recovery, and periodic heartbeats visible.
type edgeLogger struct {
	mu       sync.Mutex
	entries  map[string]*edgeLogEntry
	reminder time.Duration
}

func newEdgeLogger(reminder time.Duration) *edgeLogger {
	if reminder <= 0 {
		reminder = 10 * time.Minute
	}
	return &edgeLogger{
		entries:  make(map[string]*edgeLogEntry),
		reminder: reminder,
	}
}

func (e *edgeLogger) LogError(key, prefix string, err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	now := time.Now()
	e.mu.Lock()
	entry, ok := e.entries[key]
	if !ok {
		e.entries[key] = &edgeLogEntry{lastMsg: msg, lastLogged: now}
		e.mu.Unlock()
		log.Printf("%s: %s", prefix, msg)
		return
	}
	if entry.lastMsg != msg {
		prevSuppressed := entry.suppressed
		entry.lastMsg = msg
		entry.lastLogged = now
		entry.suppressed = 0
		e.mu.Unlock()
		if prevSuppressed > 0 {
			log.Printf("%s: %s (suppressed %d prior identical errors)", prefix, msg, prevSuppressed)
		} else {
			log.Printf("%s: %s", prefix, msg)
		}
		return
	}
	if now.Sub(entry.lastLogged) >= e.reminder {
		suppressed := entry.suppressed
		entry.lastLogged = now
		entry.suppressed = 0
		e.mu.Unlock()
		log.Printf("%s: %s (still failing; suppressed %d identical errors)", prefix, msg, suppressed)
		return
	}
	entry.suppressed++
	e.mu.Unlock()
}

func (e *edgeLogger) Clear(key, recoveredMsg string) {
	e.mu.Lock()
	entry, ok := e.entries[key]
	if !ok {
		e.mu.Unlock()
		return
	}
	suppressed := entry.suppressed
	delete(e.entries, key)
	e.mu.Unlock()
	if recoveredMsg != "" {
		if suppressed > 0 {
			log.Printf("%s (after %d suppressed errors)", recoveredMsg, suppressed)
		} else {
			log.Printf("%s", recoveredMsg)
		}
	}
}
