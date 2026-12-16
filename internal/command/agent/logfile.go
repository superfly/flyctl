package agent

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/superfly/flyctl/flyctl"
)

const defaultMaxAgentLogBytes int64 = 100 << 20

func openAgentLog(path string, maxBytes int64) (io.Writer, func(), error) {
	// Only rotate files in the directory StartDaemon manages. A custom
	// log path doesn't give us ownership of neighboring files.
	if filepath.Dir(path) != filepath.Join(flyctl.ConfigDir(), "agent-logs") || filepath.Ext(path) != ".log" {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, nil, err
		}

		return f, func() {
			_ = f.Sync()
			_ = f.Close()
		}, nil
	}

	w, err := openRotatingLogWriter(path, maxBytes)
	if err != nil {
		return nil, nil, err
	}

	return w, func() { _ = w.Close() }, nil
}

// Session loggers share the writer, but each has its own logger lock.
type rotatingLogWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	file     *os.File
	info     os.FileInfo
	written  int64
	closed   bool
}

func openRotatingLogWriter(path string, maxBytes int64) (*rotatingLogWriter, error) {
	// StartDaemon has already created a private file for this agent.
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular agent log", path)
	}

	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}

	// Keep the beginning of an oversized log, including startup diagnostics.
	// On Windows an append-only handle cannot truncate, so seek explicitly.
	w := &rotatingLogWriter{path: path, maxBytes: maxBytes, file: f}
	if err = w.checkFile(info); err == nil && w.info.Size() > maxBytes {
		err = f.Truncate(maxBytes)
	}
	if err == nil {
		w.written, err = f.Seek(0, io.SeekEnd)
	}
	if err != nil {
		_ = f.Close()

		return nil, err
	}

	return w, nil
}

// Keep the file identity across a failed rename. Never rotate a replacement
// that someone else put at this path.
func (w *rotatingLogWriter) checkFile(info os.FileInfo) error {
	if w.info == nil && w.file != nil {
		var err error
		w.info, err = w.file.Stat()
		if err != nil {
			return err
		}
	}
	if !os.SameFile(info, w.info) {
		return fmt.Errorf("agent log %s was replaced", w.path)
	}

	return nil
}

func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, os.ErrClosed
	}
	// Never split a record across files. Doctor filters each log by line.
	if int64(len(p)) > w.maxBytes {
		return 0, fmt.Errorf("agent log record exceeds %d bytes", w.maxBytes)
	}

	info, err := os.Lstat(w.path)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	if info != nil {
		if err := w.checkFile(info); err != nil {
			return 0, err
		}
	}
	if info == nil || w.file == nil || w.written+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(info != nil); err != nil {
			return 0, err
		}
	}

	n, err := w.file.Write(p)
	w.written += int64(n)

	return n, err
}

func (w *rotatingLogWriter) rotateLocked(exists bool) error {
	// Windows needs the handle closed before rename. Leave it nil on
	// failure so the next write retries, even if the rename succeeded.
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		if err != nil {
			return err
		}
	}

	// Both generations must match the *.log glob used by doctor and pruning.
	if exists {
		prev := strings.TrimSuffix(w.path, ".log") + ".1.log"
		if err := os.Rename(w.path, prev); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(w.path), 0o700); err != nil {
		return err
	}

	// The new file is empty. If creation fails the next write can retry
	// without touching the previous generation.
	w.info, w.written = nil, 0
	var err error
	w.file, err = os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)

	return err
}

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true
	if w.file == nil {
		return nil
	}
	_ = w.file.Sync()
	err := w.file.Close()
	w.file = nil

	return err
}
