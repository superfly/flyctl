package cli_test

import (
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
)

// Record both API clients' requests below their retries. Only the deploy
// organization case gets past the app lookup.
type lookupTimeoutTransport struct {
	appOK    bool
	requests []string
}

func (tr *lookupTimeoutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tr.requests = append(tr.requests, r.Method+" "+r.URL.String())
	if tr.appOK && r.URL.Path == "/v1/apps/example" {
		body := `{"name":"example","organization":{"slug":"owner","internal_numeric_id":42}}`

		return &http.Response{Request: r, StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}

	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connectex", syscall.Errno(10060))}
}
