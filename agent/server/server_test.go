package server

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/superfly/flyctl/internal/flyerr"
)

func TestListenErrorExpectedOnlyWhenUnixSocketsAreBlocked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		call  string
		errno syscall.Errno
		want  bool
	}{
		{"socket creation refused", "socket", syscall.EPERM, true},
		{"bind to this path refused", "bind", syscall.EPERM, false},
		{"out of file descriptors", "socket", syscall.EMFILE, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := &net.OpError{Op: "listen", Net: "unix", Err: os.NewSyscallError(tc.call, tc.errno)}

			err := listenError(cause)
			if got := flyerr.IsExpected(err); got != tc.want {
				t.Errorf("expected = %v, want %v", got, tc.want)
			}
			if !errors.Is(err, tc.errno) || !strings.HasPrefix(err.Error(), "failed binding: "+cause.Error()) {
				t.Errorf("listenError() = %q, want it to keep the cause", err)
			}
			if got := strings.Contains(err.Error(), "needs unix sockets"); got != tc.want {
				t.Errorf("explains blocked sockets = %v, want %v: %q", got, tc.want, err)
			}
		})
	}
}

func TestLatestChangeMissingConfigFile(t *testing.T) {
	at, err := latestChange(filepath.Join(t.TempDir(), "config.yml"))
	if err != nil {
		t.Fatalf("latestChange() error = %v, want nil", err)
	}

	if !at.IsZero() {
		t.Errorf("latestChange() = %v, want zero time", at)
	}
}

func TestLatestChangeExistingConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	at, err := latestChange(path)
	if err != nil {
		t.Fatalf("latestChange() error = %v, want nil", err)
	}

	if at.IsZero() {
		t.Error("latestChange() = zero time, want the file's mtime")
	}
}
