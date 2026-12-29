package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentStartLockMissingDirectory(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "missing", "agent.sock")
	t.Setenv(SocketPathEnvKey, socket)
	_, err := StartDaemon(t.Context())
	var pe *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pe) ||
		err.Error() != "failed to acquire agent start lock: "+pe.Err.Error() || strings.Contains(err.Error(), socket) {
		t.Fatalf("want a lock file error without the private path, got %v", err)
	}
}

func TestAgentStartLockContention(t *testing.T) {
	t.Setenv(SocketPathEnvKey, filepath.Join(t.TempDir(), "agent.sock"))
	unlock, err := lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	_, err = lock(t.Context())
	if !errors.As(err, new(alreadyStartingError)) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected contention, got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = lock(ctx); err != context.Canceled {
		t.Fatalf("expected cancellation, got %v", err)
	}
}
