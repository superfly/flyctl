package mpg

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestResponseSnippet(t *testing.T) {
	t.Run("empty body uses status text", func(t *testing.T) {
		if got := ResponseSnippet(http.StatusServiceUnavailable, []byte("  \n")); got != "Service Unavailable" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("whitespace collapses to one line", func(t *testing.T) {
		got := ResponseSnippet(http.StatusBadGateway, []byte("<html>\n  <h1>502</h1>\n</html>\n"))
		if got != "<html> <h1>502</h1> </html>" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("long body is truncated on a rune boundary", func(t *testing.T) {
		body := strings.Repeat("é", maxErrorBodyLen) // 2 bytes per rune
		got := ResponseSnippet(http.StatusBadGateway, []byte(body))
		if !utf8.ValidString(got) {
			t.Fatalf("snippet is not valid UTF-8: %q", got)
		}
		if !strings.HasSuffix(got, "…") || len(got) > maxErrorBodyLen+len("…") {
			t.Fatalf("snippet not truncated: len=%d", len(got))
		}
	})

	t.Run("control characters and invalid UTF-8 are dropped", func(t *testing.T) {
		got := ResponseSnippet(http.StatusBadGateway, []byte("\x1b[2Jbad\xff\xfegateway\x07"))
		if got != "[2Jbadgateway" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("binary body still gives a snippet", func(t *testing.T) {
		body := []byte(strings.Repeat("\x80", 1000) + "tail")
		if got := ResponseSnippet(http.StatusBadGateway, body); got != "tail" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestCreateUserError(t *testing.T) {
	hint := "; the user may have been created anyway, so run `fly mpg users list c-1` before retrying"
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"detail is shown", 422, `{"errors":{"detail":"bad name"}}`, "the API returned status 422 for cluster c-1: bad name"},
		{"error field is shown", 422, `{"error":"username must be lowercase"}`, "the API returned status 422 for cluster c-1: username must be lowercase"},
		{"message field is shown", 400, `{"message":"bad role"}`, "the API returned status 400 for cluster c-1: bad role"},
		{"other JSON is shown with passwords redacted", 500, `{"errors":["boom"],"connection_uri":"postgres://u:secret@h/db","password":"secret"}`,
			`the API returned status 500 for cluster c-1: {"errors":["boom"],"connection_uri":"postgres://u:REDACTED@h/db","password":"REDACTED"}` + hint},
		{"field errors are shown", 422, `{"errors":{"username":["has already been taken"]}}`, `the API returned status 422 for cluster c-1: {"errors":{"username":["has already been taken"]}}`},
		{"almost-JSON is redacted too", 500, "\ufeff{\"connection_uri\":\"postgresql://u:secret@h/db\"}", `the API returned status 500 for cluster c-1: {"connection_uri":"postgresql://u:REDACTED@h/db"}` + hint},
		{"proxy timeout keeps the hint", 408, "", "the API returned status 408 for cluster c-1: Request Timeout" + hint},
		{"plain client error has no hint", 409, `{"error":"user already exists"}`, "the API returned status 409 for cluster c-1: user already exists"},
		{"5xx detail keeps the hint", 503, `{"errors":{"detail":"db timeout"}}`, "the API returned status 503 for cluster c-1: db timeout" + hint},
		{"rate limit has no hint", 429, "", "the API returned status 429 for cluster c-1: Too Many Requests"},
		{"499 with no body", 499, "", "the API returned status 499 for cluster c-1: empty response" + hint},
		{"other password keys and escapes are redacted", 500, `{"db_password":"s3\"cr","uri":"postgres:\/\/:s3@h"}`,
			`the API returned status 500 for cluster c-1: {"db_password":"REDACTED","uri":"postgres:\/\/:REDACTED@h"}` + hint},
		{"URI without a password keeps its host", 500, `postgres://db.internal:5432/app?options=x@y`,
			`the API returned status 500 for cluster c-1: postgres://db.internal:5432/app?options=x@y` + hint},
		{"HTML is shown", 502, "<h1>Bad Gateway</h1>", "the API returned status 502 for cluster c-1: <h1>Bad Gateway</h1>" + hint},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CreateUserError("c-1", tc.status, []byte(tc.body)).Error(); got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestReadCreateUserError(t *testing.T) {
	err := ReadCreateUserError("c-1", http.StatusCreated, context.Canceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cause not wrapped: %v", err)
	}
	if !strings.Contains(err.Error(), "fly mpg users list c-1") {
		t.Fatalf("2xx read error lacks the hint: %v", err)
	}
	if strings.Contains(ReadCreateUserError("c-1", http.StatusBadRequest, context.Canceled).Error(), "users list") {
		t.Fatal("4xx read error should not suggest the user exists")
	}
}
