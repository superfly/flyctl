package jsoncontract

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCheck(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		opts    []Option
		wantErr string
	}{
		{name: "snake case document", in: `{"app_name":"x","machines":[{"id":"1","region":"ord"}]}`},
		{name: "ndjson", in: "{\"message\":\"a\"}\n{\"message\":\"b\"}\n"},
		{name: "top-level list", in: `[{"id":"1"}]`},
		{name: "pascal case", in: `{"AppName":"x"}`, wantErr: "doc[0].AppName"},
		{name: "camel case nested", in: `{"app":{"createdAt":"t"}}`, wantErr: "doc[0].app.createdAt"},
		{name: "second ndjson line", in: "{\"ok\":1}\n{\"Bad\":1}", wantErr: "doc[1].Bad"},
		{name: "user keys skipped", in: `{"env":{"DATABASE_URL":"x"}}`, opts: []Option{UserKeys("env")}},
		{name: "user keys not skipped elsewhere", in: `{"env":{"A":"x"},"Other":1}`, opts: []Option{UserKeys("env")}, wantErr: "doc[0].Other"},
		{name: "invalid", in: `{"a":`, wantErr: "invalid JSON"},
		{name: "empty", in: "  \n", wantErr: "no JSON output"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Check([]byte(tc.in), tc.opts...)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}
