package sprites

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const usageReplyJSON = `{"start":"2026-12-02T00:00:00Z","end":"2026-12-03T00:00:00Z","interval":"12h","partial":true,"usage":[
 {"start":"2026-12-02T00:00:00Z","end":"2026-12-02T12:00:00Z","sprite_ref":"default/dev","cpu_time_sec":90.5,"reserved_memory_byte_sec":7730941132800,"hot_storage_byte_sec":3865470566400,"storage_byte_sec":0,"storage_read_requests":1200,"storage_write_requests":34,"storage_delete_requests":0,"storage_ingress_bytes":1048576,"storage_egress_bytes":0,"suspend_storage_byte_sec":null,"last_recorded_at":null},
 {"start":"2026-12-02T12:00:00Z","end":"2026-12-03T00:00:00Z","sprite_ref":"default/dev","cpu_time_sec":9.5,"reserved_memory_byte_sec":0,"hot_storage_byte_sec":0,"storage_byte_sec":0,"storage_read_requests":0,"storage_write_requests":0,"storage_delete_requests":0,"storage_ingress_bytes":0,"storage_egress_bytes":2048,"suspend_storage_byte_sec":null,"last_recorded_at":null}
]}`

func TestUsageForSprite(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(usageReplyJSON))
	})

	e := newEnv(t, newUsage(), "dev", "--start", "2026-12-02T00:00:00Z", "--end", "2026-12-03T00:00:00Z", "--interval", "720m")
	require.NoError(t, runUsage(e.ctx, testSession(api)))

	require.Len(t, api.requests, 1)
	u, err := url.Parse(strings.TrimPrefix(api.requests[0], "GET "))
	require.NoError(t, err)
	assert.Equal(t, "/v1/usage/dev", u.Path)
	assert.Equal(t, url.Values{
		"start":    {"2026-12-02T00:00:00Z"},
		"end":      {"2026-12-03T00:00:00Z"},
		"interval": {"12h"},
	}, u.Query())

	out := e.out.String()
	for _, want := range []string{
		"Usage of sprite dev\n2026-12-02 00:00 to 2026-12-03 00:00 UTC, every 12h\n",
		"Partial:",
		"Dec 02 00:00",
		"Dec 02 12:00",
		"90.5 cpu-s",
		"2.000 GiB-h", // 7730941132800 byte-seconds is 2 GiB for an hour
		"Total",
		"100.0 cpu-s",
		"2.0 KiB",
	} {
		assert.Contains(t, out, want)
	}

	// The table keeps to CPU, memory, storage and egress; a named sprite
	// needs no sprite column.
	for _, gone := range []string{"Hot storage", "Reads", "1,200", "1.0 MiB", "Sprite", "default/dev"} {
		assert.NotContains(t, out, gone)
	}
}

func TestUsageOneBucketPrintsEveryFigure(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{
			"start": "2026-12-03T18:33:46.064Z", "end": "2026-12-04T18:33:46.134Z", "interval": nil, "partial": true,
			"usage": []any{map[string]any{
				"start": "2026-12-03T18:33:46.064Z", "end": "2026-12-04T18:33:46.134Z", "sprite_ref": "",
				"cpu_time_sec": 419741.0, "reserved_memory_byte_sec": 829100916316569.6,
				"hot_storage_byte_sec": 809970702483456.0, "storage_byte_sec": 103798878106130850.0,
				"storage_read_requests": 13774496, "storage_write_requests": 8135730, "storage_delete_requests": 184962,
				"storage_ingress_bytes": 29686813949952.0, "storage_egress_bytes": 7256776743321.6,
			}},
		})
	})

	e := newEnv(t, newUsage())
	require.NoError(t, runUsage(e.ctx, testSession(api)))

	out := e.out.String()
	for _, want := range []string{
		"Usage of organization acme\n2026-12-03 18:33 to 2026-12-04 18:33 UTC\n",
		"Partial:",
		"  CPU          116.6 cpu-h\n",
		"  Memory       214.5 GiB-h\n",
		"  Hot storage  209.5 GiB-h\n",
		"  Storage      26853 GiB-h\n",
		"  Reads        13,774,496\n",
		"  Writes       8,135,730\n",
		"  Deletes      184,962\n",
		"  Ingress      27 TiB\n",
		"  Egress       6.6 TiB\n",
	} {
		assert.Contains(t, out, want)
	}

	assert.NotContains(t, out, "Total")
	assertFitsTerminal(t, out)
}

func TestUsageTableFitsATerminal(t *testing.T) {
	// The figures from a busy organization.
	bucket := func(start, end, sprite string) map[string]any {
		return map[string]any{
			"start": start, "end": end, "sprite_ref": "default/" + sprite,
			"cpu_time_sec": 419741.0, "reserved_memory_byte_sec": 829100916316569.6,
			"storage_byte_sec": 103798878106130850.0, "storage_egress_bytes": 7256776743321.6,
		}
	}

	t.Run("several periods", func(t *testing.T) {
		api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSONResponse(w, map[string]any{
				"start": "2026-12-03T18:00:00Z", "end": "2026-12-03T20:00:00.5Z", "interval": "1h", "partial": false,
				"usage": []any{
					bucket("2026-12-03T18:00:00Z", "2026-12-03T19:00:00Z", ""),
					bucket("2026-12-03T19:00:00Z", "2026-12-03T20:00:00.5Z", ""),
				},
			})
		})

		e := newEnv(t, newUsage(), "--interval", "1h")
		require.NoError(t, runUsage(e.ctx, testSession(api)))
		assert.Contains(t, e.out.String(), "Dec 03 19:00")
		assert.Contains(t, e.out.String(), "Total")
		assertFitsTerminal(t, e.out.String())
	})

	t.Run("by sprite over one period", func(t *testing.T) {
		// Every row starts together, so the start column goes and a
		// 25-character sprite name still fits.
		api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSONResponse(w, map[string]any{
				"start": "2026-12-03T18:33:46.064Z", "end": "2026-12-04T18:33:46.134Z", "interval": nil, "partial": false,
				"usage": []any{
					bucket("2026-12-03T18:33:46.064Z", "2026-12-04T18:33:46.134Z", "a-sprite-with-a-long-name"),
					bucket("2026-12-03T18:33:46.064Z", "2026-12-04T18:33:46.134Z", "web"),
				},
			})
		})

		e := newEnv(t, newUsage(), "--group-by", "sprite")
		require.NoError(t, runUsage(e.ctx, testSession(api)))

		out := e.out.String()
		assert.Contains(t, out, "a-sprite-with-a-long-name")
		assert.Contains(t, out, "Total")
		assert.NotContains(t, out, "default/")
		assert.NotContains(t, out, "START")
		assertFitsTerminal(t, out)
	})
}

// assertFitsTerminal fails when a line of out is wider than 80 columns.
func assertFitsTerminal(t *testing.T, out string) {
	t.Helper()

	for _, line := range strings.Split(out, "\n") {
		assert.LessOrEqual(t, utf8.RuneCountInString(line), 80, line)
	}
}

func TestUsageStart(t *testing.T) {
	for _, tc := range []struct{ start, end, want string }{
		{"2026-12-02T00:00:00Z", "2026-12-03T00:00:00Z", "Dec 02"},
		{"2026-12-02T00:00:00Z", "2026-12-09T00:00:00Z", "Dec 02"},
		{"2026-12-02T00:00:00Z", "2026-12-02T12:00:00Z", "Dec 02 00:00"},
		{"2026-12-02T18:30:00Z", "2026-12-02T18:31:00Z", "Dec 02 18:30"},
		{"2026-12-02T18:30:15.5Z", "2026-12-02T18:30:45Z", "Dec 02 18:30:15"},
		{"2026-12-02T19:30:00+01:00", "2026-12-02T20:30:00+01:00", "Dec 02 18:30"},
		{"soon", "later", "soon"},
	} {
		assert.Equal(t, tc.want, usageStart(tc.start, tc.end), tc.start)
	}
}

func TestFormatGiBHours(t *testing.T) {
	const gibHour = 3600 * (1 << 30)

	assert.Equal(t, "2.000 GiB-h", formatGiBHours(2*gibHour))
	assert.Equal(t, "99.500 GiB-h", formatGiBHours(99.5*gibHour))
	assert.Equal(t, "214.5 GiB-h", formatGiBHours(214.489*gibHour))
	assert.Equal(t, "26853 GiB-h", formatGiBHours(26852.844*gibHour))
}

func TestFormatCPU(t *testing.T) {
	assert.Equal(t, "90.5 cpu-s", formatCPU(90.5))
	assert.Equal(t, "3599.0 cpu-s", formatCPU(3599))
	assert.Equal(t, "1.0 cpu-h", formatCPU(3600))
	assert.Equal(t, "116.6 cpu-h", formatCPU(419741))
}

func TestUsageForOrganizationDefaultsToLastDay(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"start": "a", "end": "b", "interval": nil, "partial": false, "usage": []any{}})
	})

	e := newEnv(t, newUsage(), "--group-by", "sprite")
	require.NoError(t, runUsage(e.ctx, testSession(api)))

	u, err := url.Parse(strings.TrimPrefix(api.requests[0], "GET "))
	require.NoError(t, err)
	assert.Equal(t, "/v1/usage", u.Path)
	assert.Equal(t, "sprite", u.Query().Get("group_by"))
	assert.Empty(t, u.Query().Get("end"))

	// The API takes times at millisecond precision or coarser.
	assert.Regexp(t, `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,3})?Z$`, u.Query().Get("start"))

	start, err := time.Parse(time.RFC3339Nano, u.Query().Get("start"))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(-24*time.Hour), start, time.Minute)

	assert.Contains(t, e.out.String(), "Usage of organization acme")
	assert.Contains(t, e.out.String(), "No usage recorded.")
}

func TestUsageJSONIsTheReply(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(usageReplyJSON))
	})

	e := newEnv(t, newUsage(), "dev", "--json", "--start", "2h")
	require.NoError(t, runUsage(e.ctx, testSession(api)))
	assert.JSONEq(t, usageReplyJSON, e.out.String())
}

func TestUsageValidation(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	})

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--group-by", "label"}, "--group-by must be sprite"},
		{[]string{"--start", "yesterday"}, "invalid --start"},
		{[]string{"--end", "-2h"}, "invalid --end"},
		{[]string{"--interval", "1500ms"}, "--interval must be auto or a whole number of seconds"},
		{[]string{"--follow"}, "--follow needs a sprite"},
		{[]string{"dev", "--follow", "--start", "1h"}, "--follow cannot be combined"},
		{[]string{"dev", "--follow", "--interval", "auto"}, "--interval with --follow"},
	} {
		e := newEnv(t, newUsage(), tc.args...)
		assert.ErrorContains(t, runUsage(e.ctx, testSession(api)), tc.want, tc.args)
	}
}

func TestUsageReportsAPIErrors(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		writeJSONResponse(w, map[string]any{"error": "internal_error"})
	})

	e := newEnv(t, newUsage())
	err := runUsage(e.ctx, testSession(api))
	require.ErrorContains(t, err, "failed to read usage")
	assert.ErrorContains(t, err, "could not reach its usage records")
}

func TestUsageInterval(t *testing.T) {
	for in, want := range map[string]string{
		"auto": "auto", "30s": "30s", "90s": "90s", "5m": "5m", "90m": "90m", "1h": "1h", "48h": "2d", "7d": "7d",
	} {
		got, err := usageInterval(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
}

func TestUsageFollowReadsEachPeriod(t *testing.T) {
	var (
		cancel context.CancelFunc
		calls  int
	)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		// Cancelling during the third read stops the follow there, as
		// Ctrl+C would, before it prints that read.
		if calls == 3 {
			cancel()
		}

		q := r.URL.Query()
		writeJSONResponse(w, map[string]any{
			"start": q.Get("start"), "end": q.Get("end"), "interval": nil, "partial": false,
			"usage": []any{map[string]any{"start": q.Get("start"), "end": q.Get("end"), "sprite_ref": "default/dev", "cpu_time_sec": 1.5}},
		})
	})

	e := newEnv(t, newUsage(), "dev", "--follow", "--interval", "1s")

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()

	require.NoError(t, runUsage(ctx, testSession(api)))

	require.Len(t, api.requests, 3)

	var ends []time.Time

	for _, req := range api.requests {
		u, err := url.Parse(strings.TrimPrefix(req, "GET "))
		require.NoError(t, err)
		assert.Equal(t, "/v1/usage/dev", u.Path)

		start, err := time.Parse(time.RFC3339, u.Query().Get("start"))
		require.NoError(t, err)
		end, err := time.Parse(time.RFC3339, u.Query().Get("end"))
		require.NoError(t, err)
		assert.Equal(t, time.Second, end.Sub(start))

		if len(ends) > 0 {
			assert.Equal(t, ends[len(ends)-1], start, "periods follow on without gaps")
		}

		ends = append(ends, end)
	}

	assert.WithinDuration(t, time.Now().Add(-usageFollowLag), ends[0], 3*time.Second)
	assert.Contains(t, e.out.String(), "Usage of sprite dev every 1s")
	assert.Equal(t, 2, strings.Count(e.out.String(), "1.5 cpu-s"))
}
