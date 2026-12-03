package mpg

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// maxErrorBodyLen caps how much of an unexpected response body goes into an
// error, so a proxy's HTML error page doesn't flood the terminal.
const maxErrorBodyLen = 512

// ResponseSnippet returns a short, single-line description of an unexpected
// response body for an error message: the trimmed body, cut to
// maxErrorBodyLen bytes, or the status text when the body is empty.
func ResponseSnippet(status int, body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	if s == "" {
		return http.StatusText(status)
	}

	if len(s) > maxErrorBodyLen {
		cut := maxErrorBodyLen
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}

	return s
}

// CreateUserError describes a create user request that got an unexpected
// response. A body is shown only when it's given; pass nil for a JSON body,
// which may carry credentials. After a server error the user may exist
// anyway, so the error says how to check before a retry.
func CreateUserError(clusterID string, status int, body []byte) error {
	msg := fmt.Sprintf("failed to create user for cluster %s (status %d): %s", clusterID, status, ResponseSnippet(status, body))
	if status >= http.StatusInternalServerError {
		msg += fmt.Sprintf("; the user may have been created anyway, so run `fly mpg users list %s` before retrying", clusterID)
	}

	return errors.New(msg)
}
