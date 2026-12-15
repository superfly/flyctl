package apps

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestStepForRange(t *testing.T) {
	for _, tc := range []struct {
		rng, want time.Duration
	}{
		{time.Minute, 15 * time.Second},
		{5 * time.Minute, 15 * time.Second},
		{time.Hour, 30 * time.Second},
		{6 * time.Hour, time.Minute},
		{24 * time.Hour, 5 * time.Minute},
		{48 * time.Hour, 15 * time.Minute},
		{360 * time.Hour, time.Hour},
	} {
		require.Equal(t, tc.want, stepForRange(tc.rng), "range %s", tc.rng)
	}
}

func TestParseMetricsRange(t *testing.T) {
	d, err := parseMetricsRange("90m")
	require.NoError(t, err)
	require.Equal(t, 90*time.Minute, d)

	for in, want := range map[string]string{
		"2d":     "use a Go duration",
		"30s":    "too short",
		"361h":   "longer than the 15 days",
		"90.5s":  "whole number of seconds",
		"1m0.5s": "whole number of seconds",
		"-1h":    "too short",
	} {
		_, err := parseMetricsRange(in)
		require.ErrorContains(t, err, want, in)
	}
}

func TestParseMetricsTime(t *testing.T) {
	got, err := parseMetricsTime("2026-12-15T10:00:00Z")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), got.UTC())

	got, err = parseMetricsTime("1700000000")
	require.NoError(t, err)
	require.Equal(t, int64(1700000000), got.Unix())

	_, err = parseMetricsTime("yesterday")
	require.ErrorContains(t, err, "invalid --time")
}

func TestSummaryQueries(t *testing.T) {
	names := func(qs []summaryQuery) []string {
		var out []string
		for _, q := range qs {
			out = append(out, q.name)
		}

		return out
	}

	plain := summaryQueries("my-app", "", "", time.Hour, 30*time.Second, false)
	require.NotContains(t, names(plain), "http_responses")
	require.Contains(t, plain[0].query, `fly_instance_load_average{app="my-app",minutes="1"}[30s]`)

	withHTTP := summaryQueries("my-app", "", "", time.Hour, 30*time.Second, true)
	all := ""
	for _, q := range withHTTP {
		all += q.query + "\n"
	}
	require.Contains(t, all, `histogram_quantile(0.99, sum by (le) (increase(fly_edge_http_response_time_seconds_bucket{app="my-app"}[1h])))`)
	require.Contains(t, all, `sum by (status) (increase(fly_app_http_responses_count{app="my-app"}[1h]))`)

	// The edge histogram can't be narrowed to a Machine.
	filtered := summaryQueries(`we"ird`, "m1", "iad", time.Hour, 30*time.Second, true)
	all = ""
	for _, q := range filtered {
		all += q.query + "\n"
	}
	require.NotContains(t, all, "fly_edge_")
	require.Contains(t, all, `fly_app_http_response_time_seconds_bucket{app="we\"ird",instance="m1",region="iad"}`)
}

// fakePrometheus answers the summary queries with fixed series. It answers
// with no series for queries matching none of its rules.
type rule struct{ sub, result string }

type fakePrometheus struct {
	t       *testing.T
	mu      sync.Mutex
	queries []string
	// rules map a query substring to a result JSON; the first match wins.
	rules  []rule
	status int
	body   string
}

func (f *fakePrometheus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	require.True(f.t, strings.HasPrefix(r.URL.Path, "/prometheus/my-org/api/v1/"), r.URL.Path)
	require.NoError(f.t, r.ParseForm())
	q := r.PostForm.Get("query")
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()

	if f.status != 0 {
		w.WriteHeader(f.status)
		w.Write([]byte(f.body))

		return
	}

	instant := strings.HasSuffix(r.URL.Path, "/query")
	result := "[]"
	for _, r := range f.rules {
		if strings.Contains(q, r.sub) {
			result = r.result

			break
		}
	}
	kind := "matrix"
	if instant {
		kind = "vector"
	}
	fmt.Fprintf(w, `{"status":"success","data":{"resultType":%q,"result":%s}}`, kind, result)
}

func matrix(labels string, values ...float64) string {
	var pts []string
	for i, v := range values {
		pts = append(pts, fmt.Sprintf(`[%d,"%g"]`, 1700000000+30*i, v))
	}

	return fmt.Sprintf(`{"metric":%s,"values":[%s]}`, labels, strings.Join(pts, ","))
}

func vector(labels string, v float64) string {
	return fmt.Sprintf(`{"metric":%s,"value":[1700000000,"%g"]}`, labels, v)
}

func httpMachine(id, region string) *fly.Machine {
	return &fly.Machine{ID: id, Region: region, Config: &fly.MachineConfig{
		Services: []fly.MachineService{{Ports: []fly.MachinePort{{Handlers: []string{"tls", "http"}}}}},
	}}
}

type metricsTestEnv struct {
	ctx  context.Context
	out  *bytes.Buffer
	prom *fakePrometheus
}

func newMetricsTestEnv(t *testing.T, args []string, jsonOut bool, machines []*fly.Machine) *metricsTestEnv {
	t.Helper()

	prom := &fakePrometheus{t: t}
	srv := httptest.NewServer(prom)
	t.Cleanup(srv.Close)

	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	tok := tokens.Parse("fm2_macaroon")
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOut, Tokens: tok, APIBaseURL: srv.URL})

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.String("app", "", "")
	flags.String("org", "", "")
	flags.String("range", "", "")
	flags.String("step", "", "")
	flags.String("time", "", "")
	flags.String("machine", "", "")
	flags.String("region", "", "")
	require.NoError(t, flags.Parse(args))
	ctx = flag.NewContext(ctx, flags)

	// Prometheus is on the API host, not wherever FLY_UIEX_BASE_URL points.
	uiexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request to the ui-ex base URL: %s", r.URL)
	}))
	t.Cleanup(uiexSrv.Close)
	uiexBase, err := url.Parse(uiexSrv.URL)
	require.NoError(t, err)
	u, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{BaseURL: uiexBase, Tokens: tok})
	require.NoError(t, err)
	ctx = uiexutil.NewContextWithClient(ctx, u)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(ctx context.Context, name string) (*flaps.App, error) {
			if name != "my-app" {
				return nil, fmt.Errorf("app %s not found", name)
			}

			return &flaps.App{Name: name, Organization: flaps.AppOrganizationInfo{Slug: "my-org", InternalNumericID: 7}}, nil
		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			return machines, nil
		},
	})

	return &metricsTestEnv{ctx: ctx, out: out, prom: prom}
}

func TestMetricsShowWithHTTPService(t *testing.T) {
	env := newMetricsTestEnv(t, []string{"--range", "1h"}, false, []*fly.Machine{httpMachine("m1", "iad"), httpMachine("m2", "ord")})
	ctx := appconfig.WithName(env.ctx, "my-app")
	env.prom.rules = []rule{
		{`minutes="1"`, "[" + matrix(`{"instance":"m1","region":"iad"}`, 0.1, 0.9, 0.2) + "," +
			matrix(`{"instance":"gone","region":"iad"}`, 5) + "]"},
		// Used memory, before the total its query also names.
		{`- fly_instance_memory_mem_available`, "[" + matrix(`{"instance":"m1","region":"iad"}`, 100<<20, 300<<20) + "]"},
		{`mem_total{`, "[" + matrix(`{"instance":"m1","region":"iad"}`, 1<<30) + "]"},
		{`net_recv_bytes`, "[" + matrix(`{}`, 1000, 3000) + "]"},
		{`by (status)`, "[" + vector(`{"status":"200"}`, 90) + "," + vector(`{"status":"500"}`, 10) + "]"},
		{`fly_app_concurr`, "[" + matrix(`{"instance":"m2","region":"ord"}`, 1, 3) + "]"},
		{`histogram_quantile(0.5,`, "[" + vector(`{}`, 0.012) + "]"},
	}

	require.NoError(t, runMetricsShow(ctx))
	got := env.out.String()

	require.Contains(t, got, "Metrics for my-app over the last 1h (2 Machines, a point every 30s)")
	require.Contains(t, got, "Load average")
	require.Regexp(t, `m1\s+│ iad\s+│ 0\.20 .*│ 0\.40\s+│ 0\.90`, got)
	require.Contains(t, got, "1 more Machine not shown")
	require.NotContains(t, got, "gone")
	require.Regexp(t, `m1\s+│ iad\s+│ 300 MiB │ 200 MiB │ 300 MiB │ 1\.0 GiB`, got)
	require.Contains(t, got, "Swap: none configured")
	require.Regexp(t, `In\s+│ 3\.0 kB/s │ 2\.0 kB/s │ 3\.0 kB/s`, got)
	require.Regexp(t, `200\s+│ 90\s+│ 90\.0%`, got)
	require.Regexp(t, `500\s+│ 10\s+│ 10\.0%`, got)
	require.Contains(t, got, "Response time: p50 12ms")
	require.Regexp(t, `m2\s+│ ord\s+│ 3\s+│ 2\s+│ 3`, got)

	for _, q := range env.prom.queries {
		require.Contains(t, q, `app="my-app"`)
	}
}

func TestMetricsShowWithoutHTTPServiceOmitsHTTP(t *testing.T) {
	plain := &fly.Machine{ID: "m1", Region: "iad", Config: &fly.MachineConfig{}}
	env := newMetricsTestEnv(t, []string{"--range", "1h"}, false, []*fly.Machine{plain})
	ctx := appconfig.WithName(env.ctx, "my-app")
	env.prom.rules = []rule{{`minutes="1"`, "[" + matrix(`{"instance":"m1","region":"iad"}`, 0.5) + "]"}}

	require.NoError(t, runMetricsShow(ctx))
	got := env.out.String()
	require.Contains(t, got, "Load average")
	require.NotContains(t, got, "HTTP")
	require.NotContains(t, got, "Concurrency")
	for _, q := range env.prom.queries {
		require.NotContains(t, q, "fly_app_")
		require.NotContains(t, q, "fly_edge_")
	}
}

func TestMetricsShowNoData(t *testing.T) {
	for _, tc := range []struct {
		name     string
		machines []*fly.Machine
		want     string
	}{
		{"no Machines", nil, "no Machines match"},
		{"stopped Machines", []*fly.Machine{httpMachine("m1", "iad")}, "may have been stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMetricsTestEnv(t, []string{"--range", "1h"}, false, tc.machines)
			require.NoError(t, runMetricsShow(appconfig.WithName(env.ctx, "my-app")))
			require.Contains(t, env.out.String(), tc.want)
		})
	}
}

func TestMetricsShowOnlyDestroyedMachinesReported(t *testing.T) {
	plain := &fly.Machine{ID: "m1", Region: "iad", Config: &fly.MachineConfig{}}
	env := newMetricsTestEnv(t, []string{"--range", "1h"}, false, []*fly.Machine{plain})
	env.prom.rules = []rule{
		{`minutes="1"`, "[" + matrix(`{"instance":"gone1","region":"iad"}`, 1) + "," + matrix(`{"instance":"gone2","region":"iad"}`, 2) + "]"},
	}

	require.NoError(t, runMetricsShow(appconfig.WithName(env.ctx, "my-app")))
	got := env.out.String()
	require.Contains(t, got, "Load average: no data from the app's current Machines; 2 Machines no longer in the app reported, and --json has their series.")
	require.Contains(t, got, "Memory: no data\n")
}

func TestMetricsShowHTTPCountsRoundingToZero(t *testing.T) {
	env := newMetricsTestEnv(t, []string{"--range", "1h"}, false, []*fly.Machine{httpMachine("m1", "iad")})
	env.prom.rules = []rule{
		{`minutes="1"`, "[" + matrix(`{"instance":"m1","region":"iad"}`, 1) + "]"},
		{`by (status)`, "[" + vector(`{"status":"200"}`, 0.3) + "," + vector(`{"status":"500"}`, 0.1) + "]"},
	}

	require.NoError(t, runMetricsShow(appconfig.WithName(env.ctx, "my-app")))
	got := env.out.String()
	require.Contains(t, got, "HTTP: no responses in the last 1h")
	require.NotContains(t, got, "HTTP responses")
}

func TestMetricsShowJSON(t *testing.T) {
	env := newMetricsTestEnv(t, []string{"--range", "24h", "--machine", "m1"}, true, []*fly.Machine{httpMachine("m1", "iad"), httpMachine("m2", "iad")})
	env.prom.rules = []rule{
		{`minutes="1"`, "[" + matrix(`{"instance":"m1","region":"iad"}`, 1, 2, 3) + "]"},
		{`by (status)`, "[" + vector(`{"status":"200"}`, 4) + "]"},
	}

	require.NoError(t, runMetricsShow(appconfig.WithName(env.ctx, "my-app")))

	var got metricsSummary
	require.NoError(t, json.Unmarshal(env.out.Bytes(), &got))
	require.Equal(t, "my-org", got.Org)
	require.Equal(t, "24h", got.Range)
	require.EqualValues(t, 300, got.StepSeconds)
	require.Equal(t, "m1", got.Machine)
	require.Equal(t, []string{"m1"}, got.MachineIDs)
	require.True(t, got.HTTPService)
	require.Equal(t, "load_average_1m", got.Series[0].Name)
	require.Contains(t, got.Series[0].Query, `instance="m1"`)
	s := got.Series[0].Series[0]
	require.Equal(t, 3.0, *s.Latest)
	require.Equal(t, 2.0, *s.Avg)
	require.Equal(t, 3.0, *s.Peak)
	require.Equal(t, [2]float64{1700000060, 3}, s.Points[2])
	require.Equal(t, "http_responses", got.Totals[0].Name)
	require.Equal(t, 4.0, got.Totals[0].Values[0].Value)
}

func TestMetricsShowPrometheusError(t *testing.T) {
	env := newMetricsTestEnv(t, []string{"--range", "1h"}, false, nil)
	env.prom.status = http.StatusUnauthorized
	env.prom.body = "something went wrong resolving organization"

	err := runMetricsShow(appconfig.WithName(env.ctx, "my-app"))
	require.ErrorContains(t, err, "your token can't read metrics for organization my-org")
}

func TestMetricsShowRejectsBadRange(t *testing.T) {
	env := newMetricsTestEnv(t, []string{"--range", "30d"}, false, nil)
	err := runMetricsShow(appconfig.WithName(env.ctx, "my-app"))
	require.ErrorContains(t, err, "invalid --range")
	require.Empty(t, env.prom.queries)
}

func TestMetricsQuery(t *testing.T) {
	t.Setenv("FLY_ORG", "")
	t.Setenv("FLY_APP", "")

	t.Run("instant query for an app's org", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"sum(up) by (region)"}, false, nil)
		env.prom.rules = []rule{{"sum(up)", "[" + vector(`{"region":"iad"}`, 2) + "]"}}
		require.NoError(t, runMetricsQuery(appconfig.WithName(env.ctx, "my-app")))
		require.Regexp(t, `\{region="iad"\}\s+│ 2`, env.out.String())
	})

	t.Run("range query with --org", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"--org", "my-org", "--range", "1h", "--step", "10m", "rate(x[5m])"}, false, nil)
		env.prom.rules = []rule{{"rate(x", "[" + matrix(`{"__name__":"x","instance":"m1"}`, 1, 5, 3) + "]"}}
		require.NoError(t, runMetricsQuery(appconfig.WithName(env.ctx, "")))
		require.Regexp(t, `x\{instance="m1"\}\s+│ 3\s+│ 3\s+│ 1\s+│ 3\s+│ 5`, env.out.String())
	})

	t.Run("JSON is Prometheus' body", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"--org", "my-org", "up"}, true, nil)
		require.NoError(t, runMetricsQuery(appconfig.WithName(env.ctx, "")))
		require.Equal(t, `{"status":"success","data":{"resultType":"vector","result":[]}}`+"\n", env.out.String())
	})

	t.Run("no series", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"--org", "my-org", "up"}, false, nil)
		require.NoError(t, runMetricsQuery(appconfig.WithName(env.ctx, "")))
		require.Equal(t, "No series matched the query.\n", env.out.String())
	})

	t.Run("FLY_ORG when there is no app", func(t *testing.T) {
		t.Setenv("FLY_ORG", "my-org")
		env := newMetricsTestEnv(t, []string{"up"}, false, nil)
		require.NoError(t, runMetricsQuery(appconfig.WithName(env.ctx, "")))
	})

	t.Run("no org", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"up"}, false, nil)
		err := runMetricsQuery(appconfig.WithName(env.ctx, ""))
		require.ErrorContains(t, err, "pass --org, or --app")
		require.Empty(t, env.prom.queries)
	})

	t.Run("bad query", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"--org", "my-org", "sum("}, true, nil)
		env.prom.status = http.StatusBadRequest
		env.prom.body = `{"status":"error","errorType":"400","error":"unexpected end"}`
		err := runMetricsQuery(appconfig.WithName(env.ctx, ""))
		require.ErrorContains(t, err, "Prometheus rejected the query: unexpected end")
		require.Empty(t, env.out.String())
	})

	t.Run("too many points", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"--org", "my-org", "--range", "360h", "--step", "1s", "up"}, false, nil)
		require.ErrorContains(t, runMetricsQuery(appconfig.WithName(env.ctx, "")), "pass a larger --step")
	})

	t.Run("step without range", func(t *testing.T) {
		env := newMetricsTestEnv(t, []string{"--org", "my-org", "--step", "1m", "up"}, false, nil)
		require.ErrorContains(t, runMetricsQuery(appconfig.WithName(env.ctx, "")), "--step needs --range")
	})
}
