package apps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/tw"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/prometheus"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

// metricsSummary is what `fly apps metrics show --json` prints.
type metricsSummary struct {
	App          string    `json:"app"`
	Org          string    `json:"org"`
	Range        string    `json:"range"`
	RangeSeconds int64     `json:"range_seconds"`
	StepSeconds  int64     `json:"step_seconds"`
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
	Machine      string    `json:"machine,omitempty"`
	Region       string    `json:"region,omitempty"`
	// Machines is how many of the app's Machines match --machine and
	// --region now. Metrics can still come from Machines destroyed since.
	Machines int `json:"machines"`
	// MachineIDs are those Machines.
	MachineIDs  []string `json:"machine_ids"`
	HTTPService bool     `json:"http_service"`
	// Series are range queries: one point per step.
	Series []metricSeries `json:"series"`
	// Totals are instant queries over the whole range.
	Totals []metricTotal `json:"totals"`
}

type metricSeries struct {
	Name   string         `json:"name"`
	Unit   string         `json:"unit"`
	Query  string         `json:"query"`
	Series []seriesResult `json:"series"`
}

type seriesResult struct {
	Labels map[string]string `json:"labels"`
	Latest *float64          `json:"latest"`
	Avg    *float64          `json:"avg"`
	Peak   *float64          `json:"peak"`
	// Points are [unix seconds, value] pairs.
	Points [][2]float64 `json:"points"`
}

type metricTotal struct {
	Name   string        `json:"name"`
	Unit   string        `json:"unit"`
	Query  string        `json:"query"`
	Values []totalResult `json:"values"`
}

type totalResult struct {
	Labels map[string]string `json:"labels"`
	Value  float64           `json:"value"`
}

type summaryQuery struct {
	name, unit, query string
	// instant queries are evaluated once at the end of the range.
	instant bool
	// labels are added to each result, to tell apart queries that share a name.
	labels map[string]string
}

// promString quotes s as a PromQL string.
func promString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)

	return `"` + s + `"`
}

func durationLabel(d time.Duration) string {
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	default:
		return fmt.Sprintf("%ds", d/time.Second)
	}
}

// summaryQueries builds the dashboard's Metrics page queries for one app.
// The dashboard samples rates and peaks over a fixed window; these use the
// step, so coarse steps don't skip samples. Per-Machine queries keep the
// instance (Machine ID) and region labels.
func summaryQueries(app, machine, region string, rng, step time.Duration, http bool) []summaryQuery {
	sel := "app=" + promString(app)
	if machine != "" {
		sel += ",instance=" + promString(machine)
	}
	if region != "" {
		sel += ",region=" + promString(region)
	}
	w := durationLabel(step)
	r := durationLabel(rng)

	qs := []summaryQuery{}
	for _, m := range []string{"1", "5", "15"} {
		qs = append(qs, summaryQuery{
			name:  "load_average_" + m + "m",
			unit:  "load",
			query: fmt.Sprintf(`max by (instance, region) (max_over_time(fly_instance_load_average{%s,minutes="%s"}[%s]))`, sel, m, w),
		})
	}
	qs = append(qs,
		summaryQuery{
			name:  "memory_total",
			unit:  "bytes",
			query: fmt.Sprintf(`max by (instance, region) (fly_instance_memory_mem_total{%s})`, sel),
		},
		summaryQuery{
			name:  "memory_used",
			unit:  "bytes",
			query: fmt.Sprintf(`max by (instance, region) (fly_instance_memory_mem_total{%[1]s} - fly_instance_memory_mem_available{%[1]s})`, sel),
		},
		summaryQuery{
			name:  "swap_total",
			unit:  "bytes",
			query: fmt.Sprintf(`max by (instance, region) (fly_instance_memory_swap_total{%s})`, sel),
		},
		summaryQuery{
			name:  "swap_used",
			unit:  "bytes",
			query: fmt.Sprintf(`max by (instance, region) (fly_instance_memory_swap_total{%[1]s} - fly_instance_memory_swap_free{%[1]s})`, sel),
		},
		summaryQuery{
			name:  "data_in",
			unit:  "bytes_per_second",
			query: fmt.Sprintf(`sum(rate(fly_instance_net_recv_bytes{%s,device="eth0"}[%s]))`, sel, w),
		},
		summaryQuery{
			name:  "data_out",
			unit:  "bytes_per_second",
			query: fmt.Sprintf(`sum(rate(fly_instance_net_sent_bytes{%s,device="eth0"}[%s]))`, sel, w),
		},
	)

	if !http {
		return qs
	}

	// The edge proxy's histogram has no instance label, and its region is
	// where requests arrived, so filtered summaries use the app proxy's.
	histogram := fmt.Sprintf(`fly_edge_http_response_time_seconds_bucket{app=%s}`, promString(app))
	if machine != "" || region != "" {
		histogram = fmt.Sprintf(`fly_app_http_response_time_seconds_bucket{%s}`, sel)
	}

	qs = append(qs,
		summaryQuery{
			name:  "http_responses",
			unit:  "responses_per_step",
			query: fmt.Sprintf(`sum by (status) (increase(fly_app_http_responses_count{%s}[%s])) > 0`, sel, w),
		},
		summaryQuery{
			name:  "concurrency",
			unit:  "connections",
			query: fmt.Sprintf(`max by (instance, region) (fly_app_concurrency{%s})`, sel),
		},
		summaryQuery{
			name:    "http_responses",
			unit:    "responses",
			instant: true,
			query:   fmt.Sprintf(`sum by (status) (increase(fly_app_http_responses_count{%s}[%s]))`, sel, r),
		},
		summaryQuery{
			name:    "http_cache",
			unit:    "responses",
			instant: true,
			query:   fmt.Sprintf(`sum by (cache) (increase(fly_app_http_responses_count{%s,cache=~".+"}[%s]))`, sel, r),
		},
	)
	for _, q := range []string{"0.5", "0.95", "0.99"} {
		qs = append(qs,
			summaryQuery{
				name:   "http_response_time",
				unit:   "seconds",
				labels: map[string]string{"quantile": q},
				query:  fmt.Sprintf(`histogram_quantile(%s, sum by (le) (increase(%s[%s])))`, q, histogram, w),
			},
			summaryQuery{
				name:    "http_response_time",
				unit:    "seconds",
				instant: true,
				labels:  map[string]string{"quantile": q},
				query:   fmt.Sprintf(`histogram_quantile(%s, sum by (le) (increase(%s[%s])))`, q, histogram, r),
			},
		)
	}

	return qs
}

func runMetricsShow(ctx context.Context) error {
	var (
		appName = appconfig.NameFromContext(ctx)
		machine = strings.TrimSpace(flag.GetString(ctx, "machine"))
		region  = strings.TrimSpace(flag.GetString(ctx, "region"))
		out     = iostreams.FromContext(ctx).Out
	)

	rng, err := parseMetricsRange(flag.GetString(ctx, "range"))
	if err != nil {
		return err
	}
	step := stepForRange(rng)

	ctx, client, err := metricsClientForApp(ctx, appName)
	if err != nil {
		return err
	}

	machines, err := flapsutil.ClientFromContext(ctx).List(ctx, appName, "")
	if err != nil {
		return fmt.Errorf("failed listing Machines for app %s: %w", appName, err)
	}
	machines = slices.DeleteFunc(machines, func(m *fly.Machine) bool {
		return (machine != "" && m.ID != machine) || (region != "" && m.Region != region)
	})

	end := time.Now().UTC().Truncate(time.Second)
	summary := &metricsSummary{
		App:          appName,
		Org:          client.Org(),
		Range:        durationLabel(rng),
		RangeSeconds: int64(rng / time.Second),
		StepSeconds:  int64(step / time.Second),
		Start:        end.Add(-rng),
		End:          end,
		Machine:      machine,
		Region:       region,
		Machines:     len(machines),
		MachineIDs:   []string{},
		HTTPService:  hasHTTPService(machines),
		Series:       []metricSeries{},
		Totals:       []metricTotal{},
	}

	for _, m := range machines {
		summary.MachineIDs = append(summary.MachineIDs, m.ID)
	}
	sort.Strings(summary.MachineIDs)

	if err := runSummaryQueries(ctx, client, summary, summaryQueries(appName, machine, region, rng, step, summary.HTTPService), step); err != nil {
		return err
	}

	if config.FromContext(ctx).JSONOutput {
		// Compact: indenting puts every point on four lines.
		return json.NewEncoder(out).Encode(summary)
	}

	return renderSummary(out, summary)
}

func hasHTTPService(machines []*fly.Machine) bool {
	for _, m := range machines {
		if m.Config == nil {
			continue
		}
		for _, s := range m.Config.Services {
			for _, p := range s.Ports {
				if slices.Contains(p.Handlers, "http") {
					return true
				}
			}
		}
	}

	return false
}

// metricsConcurrency bounds the queries in flight at once.
const metricsConcurrency = 6

func runSummaryQueries(ctx context.Context, client *prometheus.Client, summary *metricsSummary, qs []summaryQuery, step time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]*prometheus.Result, len(qs))
	sem := make(chan struct{}, metricsConcurrency)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for i, q := range qs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}

			var (
				res *prometheus.Response
				err error
			)
			if q.instant {
				res, _, err = client.Query(ctx, q.query, summary.End)
			} else {
				res, _, err = client.QueryRange(ctx, q.query, summary.Start, summary.End, step)
			}
			if err == nil {
				results[i], err = res.Decode()
			}
			if err != nil {
				// Keep the error that stopped the others, not their cancellation.
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", q.name, err)
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}

	for i, q := range qs {
		r := results[i]
		if q.instant {
			t := metricTotal{Name: q.name, Unit: q.unit, Query: q.query, Values: []totalResult{}}
			for _, s := range r.Series {
				if len(s.Points) == 0 || !finite(s.Points[0].Value) {
					continue
				}
				t.Values = append(t.Values, totalResult{Labels: withLabels(s.Labels, q.labels), Value: s.Points[0].Value})
			}
			summary.Totals = append(summary.Totals, t)

			continue
		}

		m := metricSeries{Name: q.name, Unit: q.unit, Query: q.query, Series: []seriesResult{}}
		for _, s := range r.Series {
			st := summarize(s.Points)
			if st.N == 0 {
				continue
			}
			sr := seriesResult{
				Labels: withLabels(s.Labels, q.labels),
				Latest: &st.Last,
				Avg:    &st.Avg,
				Peak:   &st.Max,
				Points: make([][2]float64, 0, st.N),
			}
			for _, p := range s.Points {
				if finite(p.Value) {
					sr.Points = append(sr.Points, [2]float64{float64(p.Time.Unix()), p.Value})
				}
			}
			m.Series = append(m.Series, sr)
		}
		sortSeries(m.Series)
		summary.Series = append(summary.Series, m)
	}

	return nil
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func withLabels(labels, extra map[string]string) map[string]string {
	out := make(map[string]string, len(labels)+len(extra))
	for k, v := range labels {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}

	return out
}

func sortSeries(s []seriesResult) {
	sort.SliceStable(s, func(i, j int) bool {
		a, b := s[i].Labels, s[j].Labels
		if a["region"] != b["region"] {
			return a["region"] < b["region"]
		}
		if a["instance"] != b["instance"] {
			return a["instance"] < b["instance"]
		}

		return a["status"] < b["status"]
	})
}

// seriesNamed returns the series of the range queries called name, merged.
func (s *metricsSummary) seriesNamed(name string) []seriesResult {
	var out []seriesResult
	for _, m := range s.Series {
		if m.Name == name {
			out = append(out, m.Series...)
		}
	}

	return out
}

func (s *metricsSummary) totalsNamed(name string) []totalResult {
	var out []totalResult
	for _, t := range s.Totals {
		if t.Name == name {
			out = append(out, t.Values...)
		}
	}

	return out
}

func (s *metricsSummary) empty() bool {
	for _, m := range s.Series {
		if len(m.Series) > 0 {
			return false
		}
	}
	for _, t := range s.Totals {
		if len(t.Values) > 0 {
			return false
		}
	}

	return true
}

// machineKey identifies a per-Machine series.
type machineKey struct{ region, instance string }

func keyOf(labels map[string]string) machineKey {
	return machineKey{region: labels["region"], instance: labels["instance"]}
}

// maxMachineRows bounds the rows of a per-Machine table.
const maxMachineRows = 20

// byMachine indexes series by Machine and returns the Machines to show: the
// app's current Machines when it has any, as series also cover Machines
// destroyed during the range. The first series ranks Machines by peak when
// there are too many to show. hidden counts the Machines left out.
func (s *metricsSummary) byMachine(series ...[]seriesResult) (keys []machineKey, maps []map[machineKey]seriesResult, hidden int) {
	current := map[string]bool{}
	for _, id := range s.MachineIDs {
		current[id] = true
	}
	seen := map[machineKey]bool{}
	maps = make([]map[machineKey]seriesResult, len(series))
	for i, ss := range series {
		maps[i] = map[machineKey]seriesResult{}
		for _, sr := range ss {
			k := keyOf(sr.Labels)
			maps[i][k] = sr
			if seen[k] {
				continue
			}
			seen[k] = true
			if len(current) > 0 && !current[k.instance] {
				hidden++

				continue
			}
			keys = append(keys, k)
		}
	}
	if len(keys) > maxMachineRows {
		peak := func(k machineKey) float64 {
			if p := maps[0][k].Peak; p != nil {
				return *p
			}

			return math.Inf(-1)
		}
		sort.SliceStable(keys, func(i, j int) bool { return peak(keys[i]) > peak(keys[j]) })
		hidden += len(keys) - maxMachineRows
		keys = keys[:maxMachineRows]
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].region != keys[j].region {
			return keys[i].region < keys[j].region
		}

		return keys[i].instance < keys[j].instance
	})

	return keys, maps, hidden
}

// table renders a titled table. Headers are shown as given.
func table(w io.Writer, title string, rows [][]string, hidden int, headers ...string) {
	fmt.Fprintln(w, title)
	t := render.NewTable(w, "", rows)
	t.Configure(func(cfg *tablewriter.Config) {
		cfg.Header.Formatting.AutoFormat = tw.Off
	})
	t.Header(headers)
	t.Render() //nolint:errcheck
	if hidden == 1 {
		fmt.Fprintln(w, "1 more Machine not shown, such as one destroyed during the range; --json has every series.")
	} else if hidden > 1 {
		fmt.Fprintf(w, "%d more Machines not shown, such as ones destroyed during the range; --json has every series.\n", hidden)
	}
	fmt.Fprintln(w)
}

func renderSummary(w io.Writer, s *metricsSummary) error {
	scope := s.App
	if s.Machine != "" {
		scope += ", Machine " + s.Machine
	}
	if s.Region != "" {
		scope += ", region " + s.Region
	}
	plural := "s"
	if s.Machines == 1 {
		plural = ""
	}
	fmt.Fprintf(w, "Metrics for %s over the last %s (%d Machine%s, a point every %s)\n\n",
		scope, s.Range, s.Machines, plural, durationLabel(time.Duration(s.StepSeconds)*time.Second))

	if s.empty() {
		if s.Machines == 0 {
			fmt.Fprintf(w, "No metrics in this range, and no Machines match: there is nothing running to report on.\n")
		} else {
			fmt.Fprintf(w, "No metrics in this range: the Machines may have been stopped the whole time.\n")
		}

		return nil
	}

	renderLoad(w, s)
	renderMemory(w, s, "Memory", "memory_used", "memory_total")
	renderSwap(w, s)
	renderNetwork(w, s)
	if s.HTTPService {
		renderHTTP(w, s)
	}

	return nil
}

func renderLoad(w io.Writer, s *metricsSummary) {
	keys, m, hidden := s.byMachine(s.seriesNamed("load_average_1m"), s.seriesNamed("load_average_5m"), s.seriesNamed("load_average_15m"))
	if len(keys) == 0 {
		noMachineData(w, "Load average", hidden)

		return
	}
	var rows [][]string
	for _, k := range keys {
		rows = append(rows, []string{
			k.instance, k.region,
			fmtLoad(m[0][k].Latest), fmtLoad(m[1][k].Latest), fmtLoad(m[2][k].Latest),
			fmtLoad(m[0][k].Avg), fmtLoad(m[0][k].Peak),
		})
	}
	table(w, "Load average", rows, hidden, "MACHINE", "REGION", "1m", "5m", "15m", "1m AVG", "1m PEAK")
}

func renderMemory(w io.Writer, s *metricsSummary, title, used, total string) {
	keys, m, hidden := s.byMachine(s.seriesNamed(used), s.seriesNamed(total))
	if len(keys) == 0 {
		noMachineData(w, title, hidden)

		return
	}
	var rows [][]string
	for _, k := range keys {
		u, t := m[0][k], m[1][k]
		rows = append(rows, []string{
			k.instance, k.region,
			fmtBytes(u.Latest), fmtBytes(u.Avg), fmtBytes(u.Peak), fmtBytes(t.Latest),
		})
	}
	table(w, title, rows, hidden, "MACHINE", "REGION", "USED", "AVG", "PEAK", "TOTAL")
}

// noMachineData says a per-Machine table has no rows. hidden Machines reported
// but are no longer in the app.
func noMachineData(w io.Writer, title string, hidden int) {
	switch hidden {
	case 0:
		fmt.Fprintf(w, "%s: no data\n\n", title)
	case 1:
		fmt.Fprintf(w, "%s: no data from the app's current Machines; 1 Machine no longer in the app reported, and --json has its series.\n\n", title)
	default:
		fmt.Fprintf(w, "%s: no data from the app's current Machines; %d Machines no longer in the app reported, and --json has their series.\n\n", title, hidden)
	}
}

func renderSwap(w io.Writer, s *metricsSummary) {
	for _, t := range s.seriesNamed("swap_total") {
		if t.Peak != nil && *t.Peak > 0 {
			renderMemory(w, s, "Swap", "swap_used", "swap_total")

			return
		}
	}
	fmt.Fprint(w, "Swap: none configured\n\n")
}

func renderNetwork(w io.Writer, s *metricsSummary) {
	var rows [][]string
	for _, d := range []struct{ name, label string }{{"data_in", "In"}, {"data_out", "Out"}} {
		for _, sr := range s.seriesNamed(d.name) {
			rows = append(rows, []string{d.label, fmtRate(sr.Latest), fmtRate(sr.Avg), fmtRate(sr.Peak)})
		}
	}
	if len(rows) == 0 {
		fmt.Fprint(w, "Network: no data\n\n")

		return
	}
	title := "Network (all Machines)"
	if s.Machine != "" || s.Region != "" {
		title = "Network"
	}
	table(w, title, rows, 0, "DIRECTION", "LATEST", "AVG", "PEAK")
}

func renderHTTP(w io.Writer, s *metricsSummary) {
	responses := s.totalsNamed("http_responses")
	sort.Slice(responses, func(i, j int) bool { return responses[i].Labels["status"] < responses[j].Labels["status"] })
	var total float64
	for _, r := range responses {
		total += r.Value
	}
	// Counts are extrapolated, so a status can round to no responses.
	var rows [][]string
	for _, r := range responses {
		if math.Round(r.Value) == 0 {
			continue
		}
		rows = append(rows, []string{
			r.Labels["status"],
			humanize.Comma(int64(math.Round(r.Value))),
			fmt.Sprintf("%.1f%%", 100*r.Value/total),
		})
	}
	if len(rows) == 0 {
		fmt.Fprintf(w, "HTTP: no responses in the last %s\n\n", s.Range)
	} else {
		fmt.Fprintln(w, "HTTP responses")
		t := render.NewTable(w, "", rows, "Status", "Count", "Share")
		t.Render() //nolint:errcheck

		var parts []string
		for _, q := range []struct{ q, label string }{{"0.5", "p50"}, {"0.95", "p95"}, {"0.99", "p99"}} {
			for _, t := range s.totalsNamed("http_response_time") {
				if t.Labels["quantile"] == q.q {
					parts = append(parts, q.label+" "+fmtSeconds(t.Value))
				}
			}
		}
		if len(parts) > 0 {
			fmt.Fprintf(w, "Response time: %s\n", strings.Join(parts, ", "))
		}

		var cacheTotal float64
		cache := s.totalsNamed("http_cache")
		for _, c := range cache {
			cacheTotal += c.Value
		}
		if cacheTotal > 0 {
			sort.Slice(cache, func(i, j int) bool { return cache[i].Value > cache[j].Value })
			parts = parts[:0]
			for _, c := range cache {
				parts = append(parts, fmt.Sprintf("%s %.1f%%", c.Labels["cache"], 100*c.Value/cacheTotal))
			}
			fmt.Fprintf(w, "Cache: %s\n", strings.Join(parts, ", "))
		}
		fmt.Fprintln(w)
	}

	keys, m, hidden := s.byMachine(s.seriesNamed("concurrency"))
	if len(keys) == 0 {
		noMachineData(w, "Concurrency", hidden)

		return
	}
	rows = nil
	for _, k := range keys {
		c := m[0][k]
		rows = append(rows, []string{k.instance, k.region, fmtCount(c.Latest), fmtCount(c.Avg), fmtCount(c.Peak)})
	}
	table(w, "Concurrency", rows, hidden, "MACHINE", "REGION", "LATEST", "AVG", "PEAK")
}

func fmtLoad(v *float64) string {
	if v == nil {
		return "-"
	}

	return fmt.Sprintf("%.2f", *v)
}

func fmtCount(v *float64) string {
	if v == nil {
		return "-"
	}
	if *v == math.Trunc(*v) {
		return fmt.Sprintf("%.0f", *v)
	}

	return fmt.Sprintf("%.1f", *v)
}

func fmtBytes(v *float64) string {
	if v == nil || *v < 0 {
		return "-"
	}

	return humanize.IBytes(uint64(*v))
}

func fmtRate(v *float64) string {
	if v == nil || *v < 0 {
		return "-"
	}

	return humanize.Bytes(uint64(*v)) + "/s"
}

func fmtSeconds(v float64) string {
	if !finite(v) {
		return "-"
	}
	if v < 1 {
		return fmt.Sprintf("%.0fms", v*1000)
	}

	return fmt.Sprintf("%.2fs", v)
}
