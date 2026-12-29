package proxy

import (
	"errors"

	"golang.org/x/sys/windows"
)

// Windows reports a taken port as WSAEADDRINUSE; syscall.EADDRINUSE there is
// an invented value that no socket call returns.
func isAddrInUse(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE)
}
