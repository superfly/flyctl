//go:build windows

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os/user"
	"sync"

	"golang.org/x/sys/windows"
)

// UseUnixSockets reports whether the installed Winsock provider supports AF_UNIX.
func UseUnixSockets() bool {
	return supportsUnixSockets()
}

var supportsUnixSockets = sync.OnceValue(func() bool {
	major, _, build := windows.RtlGetNtVersionNumbers()
	if major < 10 || major == 10 && build < 17063 {
		return false
	}

	var data windows.WSAData
	if err := windows.WSAStartup(0x202, &data); err != nil {
		return true // Let the normal socket operation report initialization errors.
	}
	defer windows.WSACleanup()
	sock, err := windows.WSASocket(windows.AF_UNIX, windows.SOCK_STREAM, 0, nil, 0, windows.WSA_FLAG_NO_HANDLE_INHERIT)
	if err == nil {
		windows.Closesocket(sock)
	}

	return err != windows.WSAEAFNOSUPPORT && err != windows.WSAEINVAL
})

func PipeName() (string, error) {
	user, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("can't query current username: %w", err)
	}

	name := `\\.\pipe\fly-agent-` + user.Username

	// derive a distinct pipe per socket override so isolated invocations
	// don't share a pipe on systems without unix socket support (the
	// distinguishing part of a generated path is its directory, so hash the
	// whole path rather than taking the basename)
	if socket := SocketPathOverride(); socket != "" {
		sum := sha256.Sum256([]byte(socket))
		name += "-" + hex.EncodeToString(sum[:6])
	}

	return name, nil
}
