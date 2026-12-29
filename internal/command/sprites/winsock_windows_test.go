package sprites

import (
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Windows reports a refused or reset connection with Winsock's codes, not
// Go's syscall.ECONNREFUSED and the like.
func TestIsRetryableWinsock(t *testing.T) {
	for _, code := range []syscall.Errno{10054, 10061, 10051} {
		err := &url.Error{Op: "Get", URL: "https://api.example", Err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connectex", code)}}
		assert.True(t, isRetryable(err), "%v", err)
	}
}
