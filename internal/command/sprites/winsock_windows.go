package sprites

import (
	"errors"
	"syscall"
)

// Winsock's codes for a connection refused, reset or aborted, a network or
// host that can't be reached, and a timeout. Go's syscall.ECONNRESET and the
// like are other numbers on Windows, and don't match these.
var winsockRetryable = []syscall.Errno{
	10050, // WSAENETDOWN
	10051, // WSAENETUNREACH
	10053, // WSAECONNABORTED
	10054, // WSAECONNRESET
	10060, // WSAETIMEDOUT
	10061, // WSAECONNREFUSED
	10065, // WSAEHOSTUNREACH
}

// isWinsockRetryable reports whether err is a Winsock error that may pass.
func isWinsockRetryable(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}

	for _, code := range winsockRetryable {
		if errno == code {
			return true
		}
	}

	return false
}
