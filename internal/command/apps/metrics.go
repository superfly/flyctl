package apps

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/prometheus"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/uiexutil"
)

const (
	// metricsRetention is how far back Fly.io's Prometheus keeps data.
	metricsRetention = 15 * 24 * time.Hour
	minMetricsRange  = time.Minute
	// maxPointsPerSeries is Prometheus' limit on a range query's points.
	maxPointsPerSeries = 11000
)

// metricsSteps are the steps the dashboard's Metrics page picks from.
var metricsSteps = []time.Duration{
	time.Hour, 30 * time.Minute, 15 * time.Minute, 5 * time.Minute,
	time.Minute, 30 * time.Second, 15 * time.Second,
}

// stepForRange picks the step the dashboard uses for a range: the largest of
// metricsSteps that fits 120 times in it, or the smallest one.
func stepForRange(r time.Duration) time.Duration {
	target := r / 120
	for _, s := range metricsSteps {
		if s <= target {
			return s
		}
	}

	return metricsSteps[len(metricsSteps)-1]
}

func newMetrics() *cobra.Command {
	const (
		short = "Show an app's metrics"
		long  = `Show an app's metrics from Fly.io's managed Prometheus: the numbers behind
the charts on the app's Metrics page in the dashboard. Without a subcommand,
this runs ` + "`fly apps metrics show`" + `. Run ` + "`fly apps metrics query`" + ` for
your own PromQL.

Metrics need a Fly.io macaroon token for the app's organization, which
` + "`fly auth login`" + ` or ` + "`fly tokens create org`" + ` give you.`
	)

	cmd := newMetricsShowCommand("metrics", short, long)
	cmd.Example = `  fly apps metrics -a my-app
  fly apps metrics -a my-app --range 24h --json`
	cmd.AddCommand(
		newMetricsShow(),
		newMetricsQuery(),
	)

	return cmd
}

func newMetricsShow() *cobra.Command {
	const short = "Summarize an app's metrics over a time range"
	cmd := newMetricsShowCommand("show", short, metricsShowLong)
	cmd.Example = `  fly apps metrics show -a my-app --range 6h
  fly apps metrics show -a my-app --machine 148e272a432968 --json`

	return cmd
}

const metricsShowLong = `Summarize an app's metrics over a time range (--range, 1h by default): load
average, memory, swap and network traffic for every app, and HTTP responses,
response times and concurrency when a Machine has a service with the http
handler. Each line gives the latest value, the average and the peak over the
range, per Machine where the dashboard charts per Machine or where Machines
differ.

The queries are the ones the dashboard's Metrics page runs. They sample at a
step chosen from the range, as the dashboard does: the range divided by 120,
rounded down to 15s, 30s, 1m, 5m, 15m, 30m or 1h, and never under 15s. So a
series has at most a few hundred points: 1h gives 120 points 30s apart, 24h
gives 288 points 5m apart. Rates, increases and peaks use the step as their
window, so no sample between two points is left out.

--range takes a Go duration such as 30m, 6h or 48h, from 1m up to 360h, the
15 days Prometheus keeps. --machine and --region narrow the summary to one
Machine or one region; response times then come from the app proxy's
histogram, which has those labels, instead of the edge proxy's.

--json prints the summary on one line: every series with its labels, latest,
average and peak, and its points as [unix time, value] pairs; totals over the
whole range; and the PromQL behind each. The human output shows the app's
current Machines, at most 20 per table; --json keeps every Machine that
reported during the range.`

func newMetricsShowCommand(usage, short, long string) *cobra.Command {
	cmd := command.New(usage, short, long, runMetricsShow,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Args = cobra.NoArgs
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
		flag.String{
			Name:        "range",
			Description: "How far back to summarize, as a Go duration (1m to 360h)",
			Default:     "1h",
		},
		flag.String{
			Name:        "machine",
			Description: "Only show this Machine (ID)",
		},
		flag.String{
			Name:        "region",
			Shorthand:   "r",
			Description: "Only show Machines in this region",
		},
	)

	return cmd
}

// parseMetricsRange reads a --range value.
func parseMetricsRange(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("invalid --range %q: use a Go duration such as 30m, 6h or 48h", s)
	}
	if d < minMetricsRange {
		return 0, fmt.Errorf("--range %s is too short: the shortest is %s", s, minMetricsRange)
	}
	if d > metricsRetention {
		return 0, fmt.Errorf("--range %s is longer than the 15 days (360h) Prometheus keeps", s)
	}
	if d%time.Second != 0 {
		return 0, fmt.Errorf("--range %s must be a whole number of seconds", s)
	}

	return d, nil
}

// parseMetricsTime reads a --time value: RFC 3339 or Unix seconds.
func parseMetricsTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Unix(0, int64(f*1e9)).UTC(), nil
	}

	return time.Time{}, fmt.Errorf("invalid --time %q: use RFC 3339 (2026-12-15T10:00:00Z) or Unix seconds", s)
}

// metricsClientForApp returns a Prometheus client for the organization that
// owns appName, with requests scoped to that organization's tokens.
func metricsClientForApp(ctx context.Context, appName string) (context.Context, *prometheus.Client, error) {
	app, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
	if err != nil {
		return ctx, nil, fmt.Errorf("failed retrieving app %s: %w", appName, err)
	}
	ctx = requestauth.WithOrganizations(ctx, uint64(app.Organization.InternalNumericID))
	client, err := metricsClient(ctx, app.Organization.Slug)

	return ctx, client, err
}

// metricsClient returns a Prometheus client for orgSlug on the API host
// (FLY_API_BASE_URL). It borrows the ui-ex client's HTTP client for its
// tracing, retries and token scoping, but not its base URL, which
// FLY_UIEX_BASE_URL can point at a host without Prometheus.
func metricsClient(ctx context.Context, orgSlug string) (*prometheus.Client, error) {
	cfg := config.FromContext(ctx)
	base, err := url.Parse(cfg.APIBaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("invalid API base URL %q: check FLY_API_BASE_URL", cfg.APIBaseURL)
	}

	return prometheus.New(uiexutil.ClientFromContext(ctx).HTTPClient(), base, orgSlug, config.Tokens(ctx)), nil
}
