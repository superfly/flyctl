package agent

import (
	"encoding/json"
	"errors"

	"github.com/superfly/flyctl/wg"
)

var (
	ErrNoSuchHost        = errors.New("host was not found in DNS")
	ErrTunnelUnavailable = errors.New("tunnel unavailable")
)

// ErrorDiagnosticsResponse is sent only for commands that opt into diagnostic replies.
// Message remains local to the agent protocol; tracing uses only bounded fields.
type ErrorDiagnosticsResponse struct {
	Message        string          `json:"message"`
	Operation      string          `json:"operation"`
	Reason         string          `json:"reason"`
	HTTPStatusCode int             `json:"http_status_code,omitempty"`
	Trace          *wg.TunnelTrace `json:"trace,omitempty"`
}

type diagnosticError struct{ detail ErrorDiagnosticsResponse }

func (e *diagnosticError) Error() string { return e.detail.Message }
func (e *diagnosticError) WireGuardFailure() (string, string, int) {
	return e.detail.Operation, e.detail.Reason, e.detail.HTTPStatusCode
}

func extractDiagnosticError(data []byte) error {
	var detail ErrorDiagnosticsResponse
	if json.Unmarshal(data[len(errorPrefix):], &detail) != nil || detail.Message == "" {
		return extractError(data)
	}
	return &diagnosticError{detail: detail}
}
