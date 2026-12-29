package machine

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

// psSortFields are the values --sort takes. The API sorts by cpu, pid, stime
// and rtime; flyctl sorts the list itself, which also allows rss.
var psSortFields = []string{"pid", "cpu", "rss", "rtime", "stime"}

func newPs() *cobra.Command {
	const (
		short = "List the processes running in a Fly Machine"
		long  = `List the processes running in a started Fly Machine, without an SSH
session: process ID, average CPU, memory in use (RSS), how long each has been
running, the TCP addresses it listens on, and its command line. Processes
without a command line, such as kernel threads and zombies, are left out
unless you pass ` + "`--all`" + `, and long command lines are shortened. With ` + "`--json`" + `, print every
process with every field the Machines API returns, including its working
directory and start time, as a JSON array.

CPU is the average over the process's lifetime, in percent of one CPU, so it
can exceed 100 on a Machine with more than one CPU. Sort with ` + "`--sort`" + `
(pid, cpu, rss, rtime or stime) and ` + "`--order`" + ` (asc or desc).

Pass a machine ID; the app is looked up from it unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or
` + "`fly.toml`" + ` sets it. With no ID, you pick a machine of the app from a list in
a terminal; without a terminal, the ID is required. The Machine must be
started.`
		usage = "ps [machine-id]"
	)

	cmd := command.New(usage, short, long, runPs,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.RangeArgs(0, 1)
	cmd.Example = `  fly machine ps 148e272a432968
  fly machine ps -a my-app --sort rss --order desc
  fly machine ps 148e272a432968 --json`

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.String{
			Name:        "sort",
			Description: "Sort processes by pid, cpu, rss, rtime or stime",
			Default:     "pid",
		},
		flag.String{
			Name:        "order",
			Description: "Sort order: asc or desc",
			Default:     "asc",
		},
		flag.Bool{
			Name:        "all",
			Description: "Include processes without a command line, such as kernel threads",
		},
		flag.JSONOutput(),
	)

	return cmd
}

// psCommandWidth is how much of a command line the table shows.
const psCommandWidth = 100

func runPs(ctx context.Context) error {
	var (
		io  = iostreams.FromContext(ctx)
		cfg = config.FromContext(ctx)
	)

	sortBy, desc, err := psSortFlags(ctx)
	if err != nil {
		return err
	}

	machine, ctx, err := selectOneMachine(ctx, "", flag.FirstArg(ctx), len(flag.Args(ctx)) > 0)
	if err != nil {
		return err
	}
	appName := appconfig.NameFromContext(ctx)

	if machine.State != fly.MachineStateStarted {
		return notStartedError(machine)
	}

	processes, err := flapsutil.ClientFromContext(ctx).GetProcesses(ctx, appName, machine.ID)
	if err != nil {
		if apiStatus(err) == http.StatusPreconditionFailed {
			// The Machine stopped between the lookup and this request.
			return flyerr.WithSuggestion(
				fmt.Errorf("can't list processes of machine %s: it isn't running: %w", machine.ID, err),
				fmt.Sprintf("Check its state with `fly machine status %s`.", machine.ID),
			)
		}

		return accessError(err, appName, "read the processes of Machines", readTokenHint)
	}
	if processes == nil {
		processes = fly.MachinePsResponse{}
	}

	sortProcesses(processes, sortBy, desc)

	if cfg.JSONOutput {
		return render.JSON(io.Out, processes)
	}

	all := flag.GetBool(ctx, "all")
	rows := make([][]string, 0, len(processes))
	hidden := 0
	for _, p := range processes {
		if !all && p.Command == "" {
			hidden++

			continue
		}
		rows = append(rows, []string{
			strconv.Itoa(int(p.Pid)),
			strconv.FormatUint(p.Cpu, 10),
			humanize.IBytes(p.Rss),
			formatRunTime(p.Rtime),
			listenAddresses(p.ListenSockets),
			truncateCommand(p.Command, psCommandWidth),
		})
	}

	if len(rows) == 0 {
		fmt.Fprintf(io.Out, "No processes reported for machine %s\n", machine.ID)
	} else if err := render.Table(io.Out, "", rows, "PID", "CPU%", "RSS", "Running", "Listening", "Command"); err != nil {
		return err
	}
	if hidden > 0 {
		fmt.Fprintf(io.ErrOut, "%d processes without a command line not shown; pass --all to include them\n", hidden)
	}

	return nil
}

// formatRunTime shows seconds as a short duration: 42s, 12m3s, 5h12m, 4d16h.
func formatRunTime(seconds uint64) string {
	d := time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
	switch {
	case d < time.Hour:
		return d.String()
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

func truncateCommand(cmd string, width int) string {
	runes := []rune(cmd)
	if len(runes) <= width {
		return cmd
	}

	return string(runes[:width-1]) + "…"
}

func psSortFlags(ctx context.Context) (field string, desc bool, err error) {
	field = strings.ToLower(flag.GetString(ctx, "sort"))
	if !slices.Contains(psSortFields, field) {
		return "", false, fmt.Errorf("invalid --sort %q: use one of %s", field, strings.Join(psSortFields, ", "))
	}

	switch order := strings.ToLower(flag.GetString(ctx, "order")); order {
	case "asc":
		return field, false, nil
	case "desc":
		return field, true, nil
	default:
		return "", false, fmt.Errorf("invalid --order %q: use asc or desc", order)
	}
}

// sortProcesses sorts by field, breaking ties by PID so the order is stable.
func sortProcesses(processes fly.MachinePsResponse, field string, desc bool) {
	key := func(p fly.ProcessStat) uint64 {
		switch field {
		case "cpu":
			return p.Cpu
		case "rss":
			return p.Rss
		case "rtime":
			return p.Rtime
		case "stime":
			return p.Stime
		default:
			return uint64(max(p.Pid, 0))
		}
	}

	slices.SortStableFunc(processes, func(a, b fly.ProcessStat) int {
		ka, kb := key(a), key(b)
		if ka == kb {
			return int(a.Pid) - int(b.Pid)
		}
		if (ka < kb) != desc {
			return -1
		}

		return 1
	})
}

func listenAddresses(sockets []fly.ListenSocket) string {
	addrs := make([]string, 0, len(sockets))
	for _, s := range sockets {
		addrs = append(addrs, s.Address)
	}

	return strings.Join(addrs, ", ")
}

func notStartedError(machine *fly.Machine) error {
	suggestion := fmt.Sprintf("Check its state with `fly machine status %s`.", machine.ID)
	switch machine.State {
	case fly.MachineStateStopped, fly.MachineStateSuspended:
		suggestion = fmt.Sprintf("Start it with `fly machine start %s`.", machine.ID)
	}

	return flyerr.WithSuggestion(
		fmt.Errorf("machine %s is %s; processes can only be listed on a started machine", machine.ID, machine.State),
		suggestion,
	)
}
