package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prometheus"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newMetricsQuery() *cobra.Command {
	const (
		short = "Run a PromQL query against an organization's metrics"
		long  = `Run a PromQL (or MetricsQL) query against Fly.io's managed Prometheus for an
organization, and print the result. The organization is --org, or the one
that owns --app. Without either flag, it is the organization of the app in
FLY_APP or fly.toml, then FLY_ORG; with none of those, the command fails
rather than guess. --org and --app can't be used together.

Without --range this is an instant query, evaluated now or at --time. With
--range it is a range query over the range that ends now or at --time,
sampled every --step. Without --step, the step is the range divided by 120,
rounded down to 15s, 30s, 1m, 5m, 15m, 30m or 1h, and never under 15s, as on
the dashboard's Metrics page. --range takes a Go duration up to 360h, the 15
days Prometheus keeps.

The query sees every series in the organization: add a label matcher such as
{app="my-app"} to narrow it. See https://fly.io/docs/monitoring/metrics/ for
the built-in metrics and their labels.

--json prints Prometheus' response unchanged. Without it, an instant query
prints one line per series, and a range query prints each series' latest,
lowest, average and highest value.`
		usage = "query <promql>"
	)

	cmd := command.New(usage, short, long, runMetricsQuery,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly apps metrics query -a my-app 'sum(fly_app_concurrency{app="my-app"}) by (region)'
  fly apps metrics query -o my-org 'max_over_time(fly_instance_load_average{minutes="1"}[5m])' --range 6h --step 5m --json`
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Org(),
		flag.JSONOutput(),
		flag.String{
			Name:        "range",
			Description: "Run a range query over this Go duration (up to 360h) instead of an instant query",
		},
		flag.String{
			Name:        "step",
			Description: "Step between points of a range query, as a Go duration (default: from --range)",
		},
		flag.String{
			Name:        "time",
			Description: "Evaluation time (instant query) or end (range query), as RFC 3339 or Unix seconds (default: now)",
		},
	)
	cmd.MarkFlagsMutuallyExclusive("app", "org")

	return cmd
}

func runMetricsQuery(ctx context.Context) error {
	var (
		query = flag.FirstArg(ctx)
		out   = iostreams.FromContext(ctx).Out
	)
	if strings.TrimSpace(query) == "" {
		return errors.New("the query is empty")
	}

	var at time.Time
	if s := flag.GetString(ctx, "time"); s != "" {
		var err error
		if at, err = parseMetricsTime(s); err != nil {
			return err
		}
	}

	var (
		rng  time.Duration
		step time.Duration
		err  error
	)
	if s := flag.GetString(ctx, "range"); s != "" {
		if rng, err = parseMetricsRange(s); err != nil {
			return err
		}
		step = stepForRange(rng)
		if s := flag.GetString(ctx, "step"); s != "" {
			if step, err = time.ParseDuration(s); err != nil || step < time.Second {
				return fmt.Errorf("invalid --step %q: use a Go duration of at least 1s, such as 30s or 5m", s)
			}
		}
		if n := int(rng / step); n > maxPointsPerSeries {
			return fmt.Errorf("--range %s with --step %s gives %d points per series; Prometheus allows %d: pass a larger --step",
				flag.GetString(ctx, "range"), durationLabel(step), n, maxPointsPerSeries)
		}
	} else if flag.IsSpecified(ctx, "step") {
		return errors.New("--step needs --range: without it, the query is an instant query")
	}

	ctx, client, err := metricsQueryClient(ctx)
	if err != nil {
		return err
	}

	var (
		res  *prometheus.Response
		body []byte
	)
	if rng == 0 {
		res, body, err = client.Query(ctx, query, at)
	} else {
		end := at
		if end.IsZero() {
			end = time.Now()
		}
		res, body, err = client.QueryRange(ctx, query, end.Add(-rng), end, step)
	}
	if err != nil {
		return err
	}

	if config.FromContext(ctx).JSONOutput {
		_, err := out.Write(body)
		if err == nil && (len(body) == 0 || body[len(body)-1] != '\n') {
			_, err = fmt.Fprintln(out)
		}

		return err
	}

	errOut := iostreams.FromContext(ctx).ErrOut
	for _, w := range res.Warnings {
		fmt.Fprintln(errOut, "Warning from Prometheus:", w)
	}
	if res.IsPartial {
		fmt.Fprintln(errOut, "Warning: Prometheus says the result is partial; some series may be missing.")
	}

	result, err := res.Decode()
	if err != nil {
		return err
	}

	return renderQueryResult(out, result)
}

// metricsQueryClient picks the organization for `fly apps metrics query`.
func metricsQueryClient(ctx context.Context) (context.Context, *prometheus.Client, error) {
	if org := flag.GetString(ctx, "org"); org != "" {
		client, err := metricsClient(ctx, org)

		return ctx, client, err
	}
	if app := appconfig.NameFromContext(ctx); app != "" {
		return metricsClientForApp(ctx, app)
	}
	if org := env.First("FLY_ORG"); org != "" {
		client, err := metricsClient(ctx, org)

		return ctx, client, err
	}

	return ctx, nil, errors.New("no organization to query: pass --org, or --app to use the app's organization")
}

func renderQueryResult(w io.Writer, r *prometheus.Result) error {
	switch r.ResultType {
	case "scalar", "string":
		if r.Scalar == nil {
			return nil
		}
		if r.ResultType == "string" {
			_, err := fmt.Fprintln(w, r.Scalar.Raw)

			return err
		}
		_, err := fmt.Fprintln(w, formatNumber(r.Scalar.Value))

		return err
	}

	if len(r.Series) == 0 {
		_, err := fmt.Fprintln(w, "No series matched the query.")

		return err
	}

	series := append([]prometheus.Series(nil), r.Series...)
	sort.SliceStable(series, func(i, j int) bool {
		return formatLabels(series[i].Labels) < formatLabels(series[j].Labels)
	})

	var rows [][]string
	if r.ResultType == "vector" {
		for _, s := range series {
			v := math.NaN()
			if len(s.Points) > 0 {
				v = s.Points[0].Value
			}
			rows = append(rows, []string{formatLabels(s.Labels), formatNumber(v)})
		}

		return render.Table(w, "", rows, "Series", "Value")
	}

	for _, s := range series {
		st := summarize(s.Points)
		rows = append(rows, []string{
			formatLabels(s.Labels),
			fmt.Sprint(st.N),
			formatNumber(st.Last),
			formatNumber(st.Min),
			formatNumber(st.Avg),
			formatNumber(st.Max),
		})
	}

	return render.Table(w, "", rows, "Series", "Points", "Latest", "Min", "Avg", "Max")
}

// formatLabels writes labels as PromQL does: {a="1", b="2"}, sorted, with the
// metric name in front.
func formatLabels(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "__name__" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", k, labels[k]))
	}

	return labels["__name__"] + "{" + strings.Join(parts, ", ") + "}"
}

func formatNumber(v float64) string {
	switch {
	case math.IsNaN(v):
		return "-"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}

	return fmt.Sprintf("%.6g", v)
}

// stats are a series' summary over its finite points.
type stats struct {
	N                   int
	Last, Min, Avg, Max float64
}

func summarize(points []prometheus.Point) stats {
	st := stats{Last: math.NaN(), Min: math.NaN(), Avg: math.NaN(), Max: math.NaN()}
	var sum float64
	for _, p := range points {
		if math.IsNaN(p.Value) || math.IsInf(p.Value, 0) {
			continue
		}
		if st.N == 0 || p.Value < st.Min {
			st.Min = p.Value
		}
		if st.N == 0 || p.Value > st.Max {
			st.Max = p.Value
		}
		st.Last = p.Value
		sum += p.Value
		st.N++
	}
	if st.N > 0 {
		st.Avg = sum / float64(st.N)
	}

	return st
}
