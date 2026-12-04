package mpg

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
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
	s = redactCredentials(strings.Join(strings.Fields(s), " "))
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

var (
	// postgres://user:secret@host → postgres://user:REDACTED@host
	uriPassword = regexp.MustCompile(`(?i)(postgres(?:ql)?://[^:/@\s"]+:)[^@\s"]+@`)
	// "password": "secret" → "password": "REDACTED"
	jsonPassword = regexp.MustCompile(`(?i)("password"\s*:\s*")[^"]*"`)
)

// redactCredentials masks passwords in connection URIs and JSON password
// fields, since an error body can carry the credentials of a created user.
func redactCredentials(s string) string {
	s = uriPassword.ReplaceAllString(s, "${1}REDACTED@")

	return jsonPassword.ReplaceAllString(s, `${1}REDACTED"`)
}

// userMayExist reports whether a create user request that got this status
// may have created the user anyway: any status that doesn't show the request
// was rejected, such as a server error or a proxy timeout.
func userMayExist(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, 499:
		return true
	}

	return status < http.StatusBadRequest || status >= http.StatusInternalServerError
}

// UserMayExistHint is appended to create user errors where the request may
// have succeeded, so a retry doesn't fail with "already exists".
func UserMayExistHint(clusterID string) string {
	return fmt.Sprintf("; the user may have been created anyway, so run `fly mpg users list %s` before retrying", clusterID)
}

// CreateUserError describes a create user request that got an unexpected
// status. Callers wrap it in "failed to create user: ", so it doesn't repeat
// that. A JSON body's message (errors.detail, error or message) is shown if
// it has one; otherwise the body itself, shortened by ResponseSnippet, with
// passwords redacted. When the user may exist anyway, the error says how to
// check before a retry.
func CreateUserError(clusterID string, status int, body []byte) error {
	reason := ResponseSnippet(status, body)
	if msg := apiErrorMessage(body); msg != "" {
		reason = ResponseSnippet(status, []byte(msg))
	}

	hint := ""
	if userMayExist(status) {
		hint = UserMayExistHint(clusterID)
	}

	return fmt.Errorf("cluster %s returned status %d: %s%s", clusterID, status, reason, hint)
}

// apiErrorMessage returns the message in a JSON error body, in any of the
// shapes the MPG APIs use, or "".
func apiErrorMessage(body []byte) string {
	var payload struct {
		Errors  json.RawMessage `json:"errors"`
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}

	var detail struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(payload.Errors, &detail) == nil && strings.TrimSpace(detail.Detail) != "" {
		return detail.Detail
	}

	for _, raw := range []json.RawMessage{payload.Error, payload.Message} {
		var msg string
		if json.Unmarshal(raw, &msg) == nil && strings.TrimSpace(msg) != "" {
			return msg
		}
	}

	return ""
}

// ReadCreateUserError reports a create user response whose body couldn't be
// read. Unless the status shows the request was rejected, the user may exist.
func ReadCreateUserError(clusterID string, status int, err error) error {
	hint := ""
	if userMayExist(status) {
		hint = UserMayExistHint(clusterID)
	}

	return fmt.Errorf("could not read the response from cluster %s (status %d): %w%s", clusterID, status, err, hint)
}
