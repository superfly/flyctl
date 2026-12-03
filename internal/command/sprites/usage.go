package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

// usageFollowLag is how far behind now a followed bucket ends. Recorded
// usage reaches the API some seconds after it happens, so a bucket read
// right at its end would miss its last seconds for good.
const usageFollowLag = 30 * time.Second

// usageFollowDefault is how often --follow reads usage without --interval.
const usageFollowDefault = time.Minute

func newUsage() *cobra.Command {
	const (
		short = "Show recorded CPU, memory, storage and storage traffic usage"

		long = `Show the usage recorded for the organization, or for one sprite: CPU time,
reserved memory, hot and stored disk, and storage requests and traffic.
Reading usage never wakes a sprite.

The period runs from --start to --end, by default the last 24 hours. Each
takes an RFC 3339 time, such as 2026-12-01T00:00:00Z, or a duration before
now, such as 2h or 7d. --interval splits the period into buckets: a duration
such as 1h, or auto for the finest that fits. --group-by sprite breaks the
organization's usage down by sprite.

--follow reads a sprite's usage once per --interval (1m by default) and prints
a row for each, until interrupted. Each row ends 30 seconds before it is read,
since usage is recorded with a delay.

Usage still being recorded, or with gaps in the records, is marked partial.
`
	)

	cmd := newCommand("usage [flags] [sprite-name]", short, long, runUsage)
	setSpriteArgs(cmd, spriteArgsOptional)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly sprites usage
  fly sprites usage --start 7d --interval 1d --group-by sprite
  fly sprites usage my-sprite --start 2026-12-01T00:00:00Z --end 2026-12-02T00:00:00Z
  fly sprites usage my-sprite --follow --interval 30s
  fly sprites usage --json | jq '.usage[0].cpu_time_sec'`

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.String{
			Name:        "start",
			Description: "Start of the period: an RFC 3339 time, or a duration before now such as 2h (default 24h before --end)",
		},
		flag.String{
			Name:        "end",
			Description: "End of the period: an RFC 3339 time, or a duration before now (default now)",
		},
		flag.String{
			Name:        "interval",
			Description: "Bucket size, such as 1h or 1d, or auto. With --follow, how often to read (default 1m)",
		},
		flag.String{
			Name:        "group-by",
			Description: "Break the organization's usage down: sprite",
		},
		flag.Bool{
			Name:        "follow",
			Shorthand:   "f",
			Description: "Keep printing a sprite's usage until interrupted",
		},
	)

	return cmd
}

// usageReply is the API's answer to a usage read.
type usageReply struct {
	Start    string        `json:"start"`
	End      string        `json:"end"`
	Interval *string       `json:"interval"`
	Partial  bool          `json:"partial"`
	Usage    []usageBucket `json:"usage"`
}

// usageBucket is one row of usage: one period, for the organization or one
// sprite.
type usageBucket struct {
	Start                 string   `json:"start"`
	End                   string   `json:"end"`
	SpriteRef             string   `json:"sprite_ref"`
	CPUTimeSec            float64  `json:"cpu_time_sec"`
	ReservedMemoryByteSec float64  `json:"reserved_memory_byte_sec"`
	HotStorageByteSec     float64  `json:"hot_storage_byte_sec"`
	StorageByteSec        float64  `json:"storage_byte_sec"`
	SuspendStorageByteSec *float64 `json:"suspend_storage_byte_sec"`
	StorageReadRequests   float64  `json:"storage_read_requests"`
	StorageWriteRequests  float64  `json:"storage_write_requests"`
	StorageDeleteRequests float64  `json:"storage_delete_requests"`
	StorageIngressBytes   float64  `json:"storage_ingress_bytes"`
	StorageEgressBytes    float64  `json:"storage_egress_bytes"`
}

func runUsage(ctx context.Context, s *session) error {
	// Without a sprite, usage covers the organization, so the directory's
	// .sprite file does not apply.
	name, err := argOrFlagSprite(ctx, flag.FirstArg(ctx))
	if err != nil {
		return err
	}

	groupBy := flag.GetString(ctx, "group-by")
	if groupBy != "" && groupBy != "sprite" {
		return fmt.Errorf("--group-by must be sprite, not %q", groupBy)
	}

	path := "/v1/usage"
	if name != "" {
		path += "/" + url.PathEscape(name)
	}

	if flag.GetBool(ctx, "follow") {
		if name == "" {
			return errors.New("--follow needs a sprite: fly sprites usage <sprite> --follow")
		}

		if flag.GetString(ctx, "start") != "" || flag.GetString(ctx, "end") != "" {
			return errors.New("--follow cannot be combined with --start or --end")
		}

		return followUsage(ctx, s, name, path)
	}

	now := time.Now().UTC()

	end, err := usageTime(flag.GetString(ctx, "end"), now)
	if err != nil {
		return fmt.Errorf("invalid --end: %w", err)
	}

	until := now
	if !end.IsZero() {
		until = end
	}

	start, err := usageTime(flag.GetString(ctx, "start"), now)
	if err != nil {
		return fmt.Errorf("invalid --start: %w", err)
	}

	if start.IsZero() {
		start = until.Add(-24 * time.Hour)
	}

	query := url.Values{}
	query.Set("start", usageTimeParam(start))

	if !end.IsZero() {
		query.Set("end", usageTimeParam(end))
	}

	if v := flag.GetString(ctx, "interval"); v != "" {
		interval, err := usageInterval(v)
		if err != nil {
			return err
		}

		query.Set("interval", interval)
	}

	if groupBy != "" {
		query.Set("group_by", groupBy)
	}

	raw, reply, err := readUsage(ctx, s, path, query)
	if err != nil {
		return err
	}

	ios := iostreams.FromContext(ctx)

	if flag.GetBool(ctx, "json") {
		_, err := ios.Out.Write(append(raw, '\n'))

		return err
	}

	what := "organization " + s.orgDisplay()
	if name != "" {
		what = "sprite " + name
	}

	return printUsage(ios.Out, what, reply, name != "" || groupBy != "")
}

// followUsage prints a sprite's usage over each period of --interval until
// the context is cancelled.
func followUsage(ctx context.Context, s *session, name, path string) error {
	ios := iostreams.FromContext(ctx)
	jsonOut := flag.GetBool(ctx, "json")

	period := usageFollowDefault

	if v := flag.GetString(ctx, "interval"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second || d%time.Second != 0 {
			return fmt.Errorf("--interval with --follow must be a whole number of seconds, such as 30s or 1m, not %q", v)
		}

		period = d
	}

	if !jsonOut {
		fmt.Fprintf(ios.Out, "Usage of sprite %s every %s, each period ending %s ago. Press Ctrl+C to stop.\n",
			name, period, usageFollowLag)
	}

	end := time.Now().Add(-usageFollowLag).Truncate(time.Second)
	start := end.Add(-period)

	if !jsonOut {
		printFollowRow(ios.Out, usageColumns(false))
	}

	for {
		query := url.Values{}
		query.Set("start", start.UTC().Format(time.RFC3339))
		query.Set("end", end.UTC().Format(time.RFC3339))

		raw, reply, err := readUsage(ctx, s, path, query)

		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			return err
		case jsonOut:
			fmt.Fprintf(ios.Out, "%s\n", compactJSON(raw))
		default:
			for _, b := range reply.Usage {
				printFollowRow(ios.Out, usageRow(b, false, reply.Partial))
			}
		}

		start, end = end, end.Add(period)

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Until(end.Add(usageFollowLag))):
		}
	}
}

// readUsage reads usage at path, returning the reply as sent and decoded.
func readUsage(ctx context.Context, s *session, path string, query url.Values) ([]byte, *usageReply, error) {
	resp, err := s.apiCall(ctx, http.MethodGet, path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read usage: %w", usageError(err))
	}
	defer resp.Body.Close() //nolint:errcheck

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read usage: %w", err)
	}

	var reply usageReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, nil, fmt.Errorf("failed to read usage: %w", err)
	}

	return raw, &reply, nil
}

// usageError explains the errors a usage read gets for want of a permission
// or because the usage backend is down.
func usageError(err error) error {
	msg := err.Error()

	switch {
	case strings.Contains(msg, "internal_error"):
		return fmt.Errorf("%w (the Sprites API could not reach its usage records; try again later)", err)
	case strings.Contains(msg, "usage.read"):
		return fmt.Errorf("%w (use a token with full access or usage.read)", err)
	default:
		return err
	}
}

// usageTimeParam formats a time as the API takes it: RFC 3339 at
// millisecond precision or coarser.
func usageTimeParam(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.999Z07:00")
}

// usageTime reads a --start or --end value: an RFC 3339 time or a duration
// before now. Empty is the zero time.
func usageTime(value string, now time.Time) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}

	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t.UTC(), nil
	}

	d, err := parseDays(value)
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("%q is neither an RFC 3339 time, such as 2026-12-01T00:00:00Z, nor a duration before now, such as 2h or 7d", value)
	}

	return now.Add(-d).Truncate(time.Millisecond), nil
}

// parseDays is time.ParseDuration that also takes a whole number of days,
// such as 7d.
func parseDays(value string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, err
		}

		return time.Duration(n) * 24 * time.Hour, nil
	}

	return time.ParseDuration(value)
}

// usageInterval converts --interval to the API's form: auto, or a whole
// number of one unit, such as 90m.
func usageInterval(value string) (string, error) {
	if value == "auto" {
		return value, nil
	}

	d, err := parseDays(value)
	if err != nil || d < time.Second || d%time.Second != 0 {
		return "", fmt.Errorf("--interval must be auto or a whole number of seconds, such as 30s, 1h or 1d, not %q", value)
	}

	for _, unit := range []struct {
		suffix string
		size   time.Duration
	}{{"d", 24 * time.Hour}, {"h", time.Hour}, {"m", time.Minute}} {
		if d%unit.size == 0 {
			return strconv.FormatInt(int64(d/unit.size), 10) + unit.suffix, nil
		}
	}

	return strconv.FormatInt(int64(d/time.Second), 10) + "s", nil
}

func printUsage(w io.Writer, what string, reply *usageReply, bySprite bool) error {
	interval := "one bucket"
	if reply.Interval != nil && *reply.Interval != "" {
		interval = "every " + *reply.Interval
	}

	fmt.Fprintf(w, "Usage of %s from %s to %s, %s\n", what, reply.Start, reply.End, interval)

	if reply.Partial {
		fmt.Fprintln(w, "Partial: part of this period is still being recorded or has gaps in its records.")
	}

	if len(reply.Usage) == 0 {
		fmt.Fprintln(w, "No usage recorded.")

		return nil
	}

	rows := make([][]string, 0, len(reply.Usage)+1)
	for _, b := range reply.Usage {
		rows = append(rows, usageRow(b, bySprite, false))
	}

	if len(reply.Usage) > 1 {
		var total usageBucket
		for _, b := range reply.Usage {
			total.CPUTimeSec += b.CPUTimeSec
			total.ReservedMemoryByteSec += b.ReservedMemoryByteSec
			total.HotStorageByteSec += b.HotStorageByteSec
			total.StorageByteSec += b.StorageByteSec
			total.StorageReadRequests += b.StorageReadRequests
			total.StorageWriteRequests += b.StorageWriteRequests
			total.StorageDeleteRequests += b.StorageDeleteRequests
			total.StorageIngressBytes += b.StorageIngressBytes
			total.StorageEgressBytes += b.StorageEgressBytes
		}

		row := usageRow(total, bySprite, false)
		row[0] = "Total"
		rows = append(rows, row)
	}

	return renderUsageRows(w, rows, bySprite)
}

func renderUsageRows(w io.Writer, rows [][]string, bySprite bool) error {
	return render.Table(w, "", rows, usageColumns(bySprite)...)
}

func usageColumns(bySprite bool) []string {
	cols := []string{"Period"}
	if bySprite {
		cols = append(cols, "Sprite")
	}

	return append(cols, "CPU", "Memory", "Hot storage", "Storage", "Reads", "Writes", "Deletes", "Ingress", "Egress")
}

// printFollowRow prints one row of --follow output in fixed-width columns, so
// rows printed one at a time line up.
func printFollowRow(w io.Writer, row []string) {
	widths := []int{-42, 14, 14, 14, 14, 8, 8, 8, 10, 10}

	var b strings.Builder
	for i, cell := range row {
		if i > 0 {
			b.WriteString("  ")
		}

		fmt.Fprintf(&b, "%*s", widths[min(i, len(widths)-1)], cell)
	}

	fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
}

// usageRow formats a bucket: CPU in seconds, memory and storage in GiB-hours,
// requests as counts and traffic in bytes. partial marks a row still being
// recorded.
func usageRow(b usageBucket, bySprite, partial bool) []string {
	period := usagePeriod(b.Start, b.End)
	if partial {
		period += " (partial)"
	}

	row := []string{period}
	if bySprite {
		row = append(row, strings.TrimPrefix(b.SpriteRef, "default/"))
	}

	return append(row,
		formatCPU(b.CPUTimeSec),
		formatGiBHours(b.ReservedMemoryByteSec),
		formatGiBHours(b.HotStorageByteSec),
		formatGiBHours(b.StorageByteSec),
		formatCount(b.StorageReadRequests),
		formatCount(b.StorageWriteRequests),
		formatCount(b.StorageDeleteRequests),
		humanize.IBytes(uint64(max(b.StorageIngressBytes, 0))),
		humanize.IBytes(uint64(max(b.StorageEgressBytes, 0))),
	)
}

// usagePeriod shows a bucket's start and end, the end without the date when
// it is the same day.
func usagePeriod(start, end string) string {
	s, err1 := time.Parse(time.RFC3339Nano, start)
	e, err2 := time.Parse(time.RFC3339Nano, end)

	if err1 != nil || err2 != nil {
		return start + " - " + end
	}

	s, e = s.UTC(), e.UTC()

	if s.Format(time.DateOnly) == e.Format(time.DateOnly) {
		return s.Format("2006-01-02 15:04:05") + " - " + e.Format("15:04:05")
	}

	return s.Format("2006-01-02 15:04:05") + " - " + e.Format("2006-01-02 15:04:05")
}

func formatCPU(sec float64) string {
	return strconv.FormatFloat(sec, 'f', 1, 64) + " cpu-s"
}

func formatGiBHours(byteSec float64) string {
	return strconv.FormatFloat(byteSec/(1<<30)/3600, 'f', 3, 64) + " GiB-h"
}

func formatCount(n float64) string {
	return humanize.Comma(int64(n))
}

// compactJSON drops the whitespace from a JSON reply, so it fits on one line
// of NDJSON.
func compactJSON(raw []byte) []byte {
	var v json.RawMessage
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}

	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}

	return out
}
