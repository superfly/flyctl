package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedact(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"set-token with a legacy token": {
			in:   "set-token str 0123456789abcdef0123456789abcdef0123456789a",
			want: "set-token str [redacted]",
		},
		"set-token with macaroons": {
			in:   "set-token str fm2_lJPECAAAAAAAAMLk+/=,fm2_abc==",
			want: "set-token str [redacted]",
		},
		// The token regex stops at the comma, so the legacy token after it
		// used to be logged in full.
		"set-token with a macaroon and a legacy token": {
			in:   "set-token str fm2_abc==,0123456789abcdef0123456789abcdef0123456789a",
			want: "set-token str [redacted]",
		},
		"set-token with a config file keeps the path": {
			in:   "set-token cfg /home/me/.fly/config.yml",
			want: "set-token cfg /home/me/.fly/config.yml",
		},
		"macaroon elsewhere": {
			in:   `{"token":"fm2_abc+/=="}`,
			want: `{"token":"fm2_[redacted]"}`,
		},
		"private key": {
			in:   `{"PrivateKey":"secret"}`,
			want: `{"PrivateKey":"[redacted]"}`,
		},
		"plain command": {
			in:   "establish personal",
			want: "establish personal",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, string(redact([]byte(tc.in))))
		})
	}
}
