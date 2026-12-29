package sprites

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ndjsonReply writes lines as an NDJSON stream.
func ndjsonReply(w http.ResponseWriter, lines ...string) {
	w.Header().Set("Content-Type", "application/x-ndjson")

	for _, line := range lines {
		_, _ = io.WriteString(w, line+"\n")
	}
}

func TestReadEvents(t *testing.T) {
	stream := `{"type":"sprite_status","status":"booting"}` + "\n\n" + `{"type":"vm","from":"stopped"}` + "\n"

	var types []string
	var from string

	err := readEvents(strings.NewReader(stream), func(ev *apiEvent) error {
		types = append(types, ev.Type)

		var fields struct {
			From string `json:"from"`
		}
		if err := ev.decode(&fields); err != nil {
			return err
		}
		if fields.From != "" {
			from = fields.From
		}

		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"sprite_status", "vm"}, types)
	assert.Equal(t, "stopped", from)
}

func TestReadEventsRejectsGarbage(t *testing.T) {
	err := readEvents(strings.NewReader("not json\n"), func(*apiEvent) error { return nil })
	require.ErrorContains(t, err, "unreadable line")
}

func TestEventErr(t *testing.T) {
	for _, tc := range []struct {
		line string
		want string
	}{
		{`{"type":"error","error":{"code":"already_running","message":"the sprite is running"}}`, "the sprite is running (already_running)"},
		{`{"type":"error","error":{"code":"not_found"}}`, "not_found"},
		{`{"type":"error","error":"boom"}`, "boom"},
		{`{"type":"error"}`, `the Sprites API reported an error: {"type":"error"}`},
	} {
		var got error

		require.NoError(t, readEvents(strings.NewReader(tc.line), func(ev *apiEvent) error {
			got = ev.err()
			return nil
		}))

		require.EqualError(t, got, tc.want)
	}
}
