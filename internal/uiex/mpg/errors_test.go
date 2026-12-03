package mpg

import (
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
}
