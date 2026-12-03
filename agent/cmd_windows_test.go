package agent

import (
	"errors"
	"net"
	"testing"

	"golang.org/x/sys/windows"
)

func TestUseUnixSocketsMatchesInstalledProvider(t *testing.T) {
	t.Chdir(t.TempDir())
	listener, err := net.Listen("unix", "agent.sock")
	if err == nil {
		defer listener.Close()
	} else if !errors.Is(err, windows.WSAEAFNOSUPPORT) && !errors.Is(err, windows.WSAEINVAL) {
		t.Fatalf("listen on local Unix socket: %v", err)
	}
	if got, want := UseUnixSockets(), err == nil; got != want {
		t.Fatalf("UseUnixSockets() = %t, want %t (listen error: %v)", got, want, err)
	}
}
