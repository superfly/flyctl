package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// defaultMaxAgentLogBytes bounds a single live agent log file (~100 MB) so a
// long-lived background agent cannot fill the disk between daemon restarts.
const defaultMaxAgentLogBytes int64 = 100 << 20

type rotatingLogWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	file     *os.File
	written  int64
}

func openRotatingLogWriter(path string, maxBytes int64) (*rotatingLogWriter, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxAgentLogBytes
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	var initial int64
	if info, statErr := f.Stat(); statErr == nil {
		initial = info.Size()
	}
	return &rotatingLogWriter{
		path:     path,
		maxBytes: maxBytes,
		file:     f,
		written:  initial,
	}, nil
}

func rotatedLogPath(path string) string {
	if base, ok := strings.CutSuffix(path, ".log"); ok {
		return base + ".1.log"
	}
	return path + ".1.log"
}

func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return 0, os.ErrClosed
	}

	if w.written > 0 && w.written+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}

	n, err := w.file.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *rotatingLogWriter) rotateLocked() error {
	_ = w.file.Sync()
	if err := w.file.Close(); err != nil {
		w.file = nil
		return err
	}
	w.file = nil

	if err := os.MkdirAll(filepath.Dir(w.path), 0o700); err != nil {
		return err
	}

	prev := rotatedLogPath(w.path)
	_ = os.Remove(prev)
	if err := os.Rename(w.path, prev); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("rotating agent log %s: %w", w.path, err)
	}

	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w.file = f
	w.written = 0
	return nil
}

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return nil
	}
	_ = w.file.Sync()
	err := w.file.Close()
	w.file = nil
	return err
}
