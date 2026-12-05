package sprites

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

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
		"Usage of sprite dev from 2026-12-02T00:00:00Z to 2026-12-03T00:00:00Z, every 12h",
		"Partial:",
		"2026-12-02 00:00:00 - 12:00:00",
		"90.5 cpu-s",
		"2.000 GiB-h", // 7730941132800 byte-seconds is 2 GiB for an hour
		"1.000 GiB-h",
		"1,200",
		"1.0 MiB",
		"Total",
		"100.0 cpu-s",
		"2.0 KiB",
	} {
		assert.Contains(t, out, want)
	}

	assert.Contains(t, out, "dev", "the sprite column drops the default cluster")
	assert.NotContains(t, out, "default/dev")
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
