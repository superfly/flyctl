package mpg

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxErrorBodyLen caps how much of an unexpected response body goes into an
// error, so a proxy's HTML error page doesn't flood the terminal.
const maxErrorBodyLen = 512

// ResponseSnippet returns a short, single-line, printable description of an
// unexpected response body for an error message: the body with whitespace
// collapsed and control characters dropped, cut to maxErrorBodyLen bytes, or
// the status text when nothing is left.
func ResponseSnippet(status int, body []byte) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}

		return r
	}, strings.ToValidUTF8(string(body), ""))
	s = strings.Join(strings.Fields(s), " ")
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

// UserMayExistHint is appended to create user errors where the request may
// have succeeded, so a retry doesn't fail with "already exists".
func UserMayExistHint(clusterID string) string {
	return fmt.Sprintf("; the user may have been created anyway, so run `fly mpg users list %s` before retrying", clusterID)
}

// CreateUserError describes a create user request that got an unexpected
// status. Callers wrap it in "failed to create user: ", so it doesn't repeat
// that. A JSON body is never echoed, since it may carry credentials: its
// errors.detail is shown if it has one, the status text if not. Any other
// body (a proxy's HTML page, say) is shown, shortened. After a server error
// the user may exist anyway, so the error says how to check.
func CreateUserError(clusterID string, status int, body []byte) error {
	reason := ResponseSnippet(status, body)
	if json.Valid(body) {
		var payload struct {
			Errors struct {
				Detail string `json:"detail"`
			} `json:"errors"`
		}
		reason = http.StatusText(status)
		if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Errors.Detail) != "" {
			reason = ResponseSnippet(status, []byte(payload.Errors.Detail))
		}
	}

	msg := fmt.Sprintf("cluster %s returned status %d: %s", clusterID, status, reason)
	if status >= http.StatusInternalServerError {
		msg += UserMayExistHint(clusterID)
	}

	return errors.New(msg)
}

// ReadCreateUserError reports a create user response whose body couldn't be
// read. Unless the status was a client error, the user may exist.
func ReadCreateUserError(clusterID string, status int, err error) error {
	hint := ""
	if status < http.StatusBadRequest || status >= http.StatusInternalServerError {
		hint = UserMayExistHint(clusterID)
	}

	return fmt.Errorf("could not read the response from cluster %s (status %d): %w%s", clusterID, status, err, hint)
}
