package mpg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/superfly/fly-go/flaps"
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
		if text := http.StatusText(status); text != "" {
			return text
		}

		return "empty response"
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
	// postgres://user:secret@host → postgres://user:REDACTED@host, also with
	// JSON-escaped slashes (postgres:\/\/) and an empty user name.
	uriPassword = regexp.MustCompile(`(?i)(postgres(?:ql)?:\\?/\\?/[^:/@\s"]*:)[^@\s"/?]+@`)
	// "password": "secret" → "password": "REDACTED", for any key containing
	// "pass" (db_password, pass, passwd), with escaped quotes in the value.
	jsonPassword = regexp.MustCompile(`(?i)("[^"]*pass[^"]*"\s*:\s*")(?:[^"\\]|\\.)*"`)
	// SQL in a psql error: WITH PASSWORD 'secret' → WITH PASSWORD 'REDACTED'.
	sqlPassword = regexp.MustCompile(`(?i)(\bpassword\s+')(?:[^']|'')*'`)
	// Elixir inspect output: password: "secret" or "password" => "secret".
	inspectPassword = regexp.MustCompile(`(?i)(\bpassword(?:"\s*=>|:)\s*\\?")(?:[^"\\]|\\[^"])*\\?"`)
)

// redactCredentials masks passwords in connection URIs, JSON password
// fields, SQL PASSWORD clauses and Elixir inspect output, since an error body can carry the credentials of a created user.
func redactCredentials(s string) string {
	s = uriPassword.ReplaceAllString(s, "${1}REDACTED@")
	s = jsonPassword.ReplaceAllString(s, `${1}REDACTED"`)
	s = sqlPassword.ReplaceAllString(s, `${1}REDACTED'`)

	return inspectPassword.ReplaceAllStringFunc(s, func(m string) string {
		sub := inspectPassword.FindStringSubmatch(m)
		closing := `"`
		if strings.HasSuffix(m, `\"`) {
			closing = `\"`
		}

		return sub[1] + "REDACTED" + closing
	})
}

// userMayExist reports whether a create user request that got this status
// may have created the user anyway: any status that doesn't show the request
// was rejected, such as a server error or a proxy timeout (408, or 499 when
// the proxy closed the connection). A 429 means the request was refused.
func userMayExist(status int) bool {
	switch status {
	case http.StatusRequestTimeout, 499:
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
	return errors.New(createUserErrorMessage(clusterID, status, body, userMayExist(status)))
}

func createUserErrorMessage(clusterID string, status int, body []byte, mayExist bool) string {
	reason := ResponseSnippet(status, body)
	if msg := apiErrorMessage(body); msg != "" {
		reason = ResponseSnippet(status, []byte(msg))
	}

	hint := ""
	if mayExist {
		hint = UserMayExistHint(clusterID)
	}

	return fmt.Sprintf("the API returned status %d for cluster %s: %s%s", status, clusterID, reason, hint)
}

// MaxResponseBody caps how much of a create user response is read. A user
// response is a few hundred bytes; anything larger is an error page.
const MaxResponseBody = 1 << 20

// NoUserError reports a 2xx create user response that names no user, such
// as an error body sent with a success status. Given the body, it shows the
// API's message if there is one. Pass status 0 and no body when the caller
// can't see the response. The request may have created the user, so it says how to
// check: reporting success would let attach fall back to the cluster's
// default credentials, or print a user that doesn't exist.
func NoUserError(clusterID string, status int, body []byte) error {
	reason := "the response named no user"
	if msg := apiErrorMessage(body); msg != "" {
		reason = ResponseSnippet(status, []byte(msg))
	}

	if status == 0 {
		return fmt.Errorf("the API reported success for cluster %s but returned no user%s", clusterID, UserMayExistHint(clusterID))
	}

	return fmt.Errorf("the API returned status %d for cluster %s but no user: %s%s", status, clusterID, reason, UserMayExistHint(clusterID))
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

	// message before error, as fly-go does: error is often a bare code.
	for _, raw := range []json.RawMessage{payload.Message, payload.Error} {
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

	return fmt.Errorf("could not read the API response for cluster %s (status %d): %w%s", clusterID, status, err, hint)
}

// PublicCreateUserError describes a failed create user request to the public
// Machines API, which v2 clusters try first. An API error gets the same text
// as CreateUserError: the API's message or a redacted snippet, not the whole
// body. Any other failure, such as a timeout or a response that couldn't be
// decoded, may have created the user, so it gets the hint. The result still
// unwraps to err, so the Request ID is printed and errors.Is works.
func PublicCreateUserError(clusterID string, err error) error {
	if err == nil {
		return nil
	}

	var flapsErr *flaps.FlapsError
	if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode != 0 {
		// FlapsError has no response headers.
		return v2CreateUserError(clusterID, flapsErr.ResponseStatusCode, flapsErr.ResponseBody, "", err)
	}

	return TransportCreateUserError(clusterID, err)
}

// TransportCreateUserError describes a create user request that got no
// response, such as a timeout or a reset connection. The request may have
// reached the API, so the error says to check before retrying, unless it
// failed to connect at all.
func TransportCreateUserError(clusterID string, err error) error {
	hint := ""
	if mayHaveReachedAPI(err) {
		hint = UserMayExistHint(clusterID)
	}

	what := "no response from the API"
	if isDecodeError(err) {
		what = "could not decode the API response"
	}

	return &createUserErr{
		msg: fmt.Sprintf("%s for cluster %s: %v%s", what, clusterID, err, hint),
		err: err,
	}
}

type createUserErr struct {
	msg string
	err error
}

func (e *createUserErr) Error() string { return e.msg }

func (e *createUserErr) Unwrap() error { return e.err }

// mayHaveReachedAPI reports whether a create user request that failed with
// err may have been processed: it failed after connecting (a timeout, a reset
// connection) or its 2xx response couldn't be decoded. A failure to resolve
// or connect, or one before the request was sent, can't have created a user.
func mayHaveReachedAPI(err error) bool {
	var dnsErr *net.DNSError
	var opErr *net.OpError
	if errors.As(err, &dnsErr) || (errors.As(err, &opErr) && opErr.Op == "dial") {
		return false
	}

	var urlErr *url.Error

	return errors.As(err, &urlErr) || isDecodeError(err) || errors.Is(err, context.DeadlineExceeded)
}

// isDecodeError reports whether err is a failure to decode a response that
// arrived, such as flaps' "failed decoding response" after a 2xx.
func isDecodeError(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return false
	}
	// flaps reads a 2xx body after the request returned, so a failure there
	// (a stream reset, a cancelled context) is not a url.Error. It wraps every
	// such failure with this text.
	if strings.Contains(err.Error(), "failed decoding response") {
		return true
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError

	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// HasAPIErrorMessage reports whether body is a JSON error in one of the
// shapes the MPG APIs use.
func HasAPIErrorMessage(body []byte) bool {
	return apiErrorMessage(body) != ""
}
