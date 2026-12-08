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

A single period prints every figure. Several periods, or --group-by sprite,
print a table of CPU, memory, storage and egress; --json carries every
figure, including hot storage and storage requests and ingress.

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
	if err := s.requireSprites2Org(ctx, "usage"); err != nil {
		return err
	}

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

	if jsonOutput(ctx) {
		_, err := ios.Out.Write(append(raw, '\n'))

		return err
	}

	what := "organization " + s.orgDisplay()
	if name != "" {
		what = "sprite " + name
	}

	return printUsage(ios.Out, what, reply, groupBy != "")
}

// followUsage prints a sprite's usage over each period of --interval until
// the context is cancelled.
func followUsage(ctx context.Context, s *session, name, path string) error {
	ios := iostreams.FromContext(ctx)
	jsonOut := jsonOutput(ctx)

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

// printUsage prints a usage reply for people: one line per figure when there
// is a single bucket, otherwise a table narrow enough for an 80-column
// terminal, with the figures most people read. bySprite adds the sprite
// column for --group-by sprite. --json carries every figure.
func printUsage(w io.Writer, what string, reply *usageReply, bySprite bool) error {
	// Two lines, so a long name doesn't push the period past 80 columns.
	period := fmt.Sprintf("%s to %s UTC", usageHeaderTime(reply.Start), usageHeaderTime(reply.End))
	if reply.Interval != nil && *reply.Interval != "" {
		period += ", every " + *reply.Interval
	}

	fmt.Fprintf(w, "Usage of %s\n%s\n", what, period)

	if reply.Partial {
		fmt.Fprintln(w, "Partial: part of this period is still being recorded or has gaps in its records.")
	}

	if len(reply.Usage) == 0 {
		fmt.Fprintln(w, "No usage recorded.")

		return nil
	}

	if len(reply.Usage) == 1 && !bySprite {
		printUsageFigures(w, reply.Usage[0])

		return nil
	}

	// When every row starts together, as --group-by sprite over one period
	// does, the header already says when, and the sprite name needs the room.
	sameStart := true
	for _, b := range reply.Usage {
		sameStart = sameStart && b.Start == reply.Usage[0].Start
	}

	dropStart := bySprite && sameStart

	rows := make([][]string, 0, len(reply.Usage)+1)
	for _, b := range reply.Usage {
		row := usageRow(b, bySprite, false)
		if dropStart {
			row = row[1:]
		}

		rows = append(rows, row)
	}

	if len(reply.Usage) > 1 {
		var total usageBucket
		for _, b := range reply.Usage {
			total.CPUTimeSec += b.CPUTimeSec
			total.ReservedMemoryByteSec += b.ReservedMemoryByteSec
			total.StorageByteSec += b.StorageByteSec
			total.StorageEgressBytes += b.StorageEgressBytes
		}

		row := usageRow(total, bySprite, false)
		if dropStart {
			row = row[1:]
		}

		row[0] = "Total"
		rows = append(rows, row)
	}

	cols := usageColumns(bySprite)
	if dropStart {
		cols = cols[1:]
	}

	return render.Table(w, "", rows, cols...)
}

// printUsageFigures prints every figure of one bucket, one per line.
func printUsageFigures(w io.Writer, b usageBucket) {
	for _, f := range [][2]string{
		{"CPU", formatCPU(b.CPUTimeSec)},
		{"Memory", formatGiBHours(b.ReservedMemoryByteSec)},
		{"Hot storage", formatGiBHours(b.HotStorageByteSec)},
		{"Storage", formatGiBHours(b.StorageByteSec)},
		{"Reads", formatCount(b.StorageReadRequests)},
		{"Writes", formatCount(b.StorageWriteRequests)},
		{"Deletes", formatCount(b.StorageDeleteRequests)},
		{"Ingress", formatBytes(b.StorageIngressBytes)},
		{"Egress", formatBytes(b.StorageEgressBytes)},
	} {
		fmt.Fprintf(w, "  %-12s %s\n", f[0], f[1])
	}
}

// usageColumns names the columns of a usage table, with the sprite column
// when bySprite.
func usageColumns(bySprite bool) []string {
	cols := []string{"Start"}
	if bySprite {
		cols = append(cols, "Sprite")
	}

	return append(cols, "CPU", "Memory", "Storage", "Egress")
}

// printFollowRow prints one row of --follow output in fixed-width columns, so
// rows printed one at a time line up.
func printFollowRow(w io.Writer, row []string) {
	widths := []int{-26, 12, 14, 16, 10}

	var b strings.Builder
	for i, cell := range row {
		if i > 0 {
			b.WriteString("  ")
		}

		fmt.Fprintf(&b, "%*s", widths[min(i, len(widths)-1)], cell)
	}

	fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
}

// usageRow formats a bucket as a row of a usage table: when it starts, the
// sprite when bySprite, CPU, memory, storage and egress. partial marks a row
// still being recorded.
func usageRow(b usageBucket, bySprite, partial bool) []string {
	start := usageStart(b.Start, b.End)
	if partial {
		start += " (partial)"
	}

	row := []string{start}
	if bySprite {
		row = append(row, strings.TrimPrefix(b.SpriteRef, "default/"))
	}

	return append(row,
		formatCPU(b.CPUTimeSec),
		formatGiBHours(b.ReservedMemoryByteSec),
		formatGiBHours(b.StorageByteSec),
		formatBytes(b.StorageEgressBytes),
	)
}

// usageHeaderTime shows a time from a usage reply to the minute, in UTC; the
// table rows and --json carry the exact times.
func usageHeaderTime(value string) string {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return value
	}

	return t.UTC().Format("2006-01-02 15:04")
}

// usageStart shows when a bucket starts, in UTC: the date alone for whole
// days, otherwise the day and time, with seconds only when they aren't zero.
// The header gives the year and the bucket size.
func usageStart(start, end string) string {
	s, err1 := time.Parse(time.RFC3339Nano, start)
	e, err2 := time.Parse(time.RFC3339Nano, end)

	if err1 != nil || err2 != nil {
		return start
	}

	s, e = s.UTC(), e.UTC()

	const day = 24 * time.Hour

	switch {
	case s.Equal(s.Truncate(day)) && e.Sub(s) > 0 && e.Sub(s)%day == 0:
		return s.Format("Jan 02")
	case s.Equal(s.Truncate(time.Minute)):
		return s.Format("Jan 02 15:04")
	default:
		return s.Format("Jan 02 15:04:05")
	}
}

// formatCPU shows CPU time in cpu-seconds, or cpu-hours from an hour up.
func formatCPU(sec float64) string {
	if sec >= 3600 {
		return strconv.FormatFloat(sec/3600, 'f', 1, 64) + " cpu-h"
	}

	return strconv.FormatFloat(sec, 'f', 1, 64) + " cpu-s"
}

// formatGiBHours shows byte-seconds as GiB-hours: three decimals below 100,
// one below 1000 and none from there, where the rest is noise that costs
// width.
func formatGiBHours(byteSec float64) string {
	h := byteSec / (1 << 30) / 3600

	decimals := 3
	switch {
	case h >= 1000:
		decimals = 0
	case h >= 100:
		decimals = 1
	}

	return strconv.FormatFloat(h, 'f', decimals, 64) + " GiB-h"
}

func formatCount(n float64) string {
	return humanize.Comma(int64(n))
}

// formatBytes shows a byte count in binary units; a negative count is 0 B.
func formatBytes(n float64) string {
	return humanize.IBytes(uint64(max(n, 0)))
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
