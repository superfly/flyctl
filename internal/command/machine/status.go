package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/alecthomas/chroma/quick"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/format"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newStatus() *cobra.Command {
	const (
		short = "Show the status and details of a Fly Machine"
		long  = `Show a Fly Machine's state, image, region, size, health checks and recent
events, in any state. With ` + "`--json`" + `, print the whole machine, including its
state, config, checks and events, as JSON. With ` + "`--display-config`" + `, print only
the machine's config as JSON.

Pass a machine ID; the app is looked up from it unless ` + "`--app`" + `, ` + "`FLY_APP`" + ` or
` + "`fly.toml`" + ` sets it. With no ID, you pick a machine of the app from a list in
a terminal; without a terminal, the ID is required. To see all of an app's
machines, use ` + "`fly machine list`" + `.`

		usage = "status [id]"
	)

	cmd := command.New(usage, short, long, runMachineStatus,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.RangeArgs(0, 1)

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.Bool{
			Name:        "display-config",
			Description: "Display only the machine config as JSON, even with FLY_JSON set",
			Shorthand:   "d",
		},
		flag.JSONOutput(),
	)

	cmd.MarkFlagsMutuallyExclusive("display-config", "json")

	return cmd
}

func optJSONStrings(v []string) string {
	if len(v) > 0 {
		bytes, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("error: %v", err)
		}

		return string(bytes)
	} else {
		return ""
	}
}

func rootfsUsageSummary(machine *fly.Machine) string {
	var latest *fly.MachineEvent
	for _, event := range machine.Events {
		if event == nil || event.Request == nil || event.Request.RootfsUsage == nil {
			continue
		}
		latest = event

		break
	}
	if latest != nil {
		usage := latest.Request.RootfsUsage
		if usage.ImageBytes != nil && usage.OverlayBytes != nil && *usage.ImageBytes <= math.MaxUint64-*usage.OverlayBytes {
			size := humanize.IBytes(*usage.ImageBytes + *usage.OverlayBytes)
			if machine.State == "stopped" || machine.State == "suspended" {
				return size
			}

			return fmt.Sprintf("%s (measured %s)", size, format.RelativeTime(latest.Time()))
		}
	}

	return "unknown (measured at next stop/suspend)"
}

func runMachineStatus(ctx context.Context) (err error) {
	io := iostreams.FromContext(ctx)

	machineID := flag.FirstArg(ctx)
	haveMachineID := len(flag.Args(ctx)) > 0
	machine, ctx, err := selectOneMachine(ctx, "", machineID, haveMachineID)
	if err != nil {
		return err
	}

	checksRows := [][]string{}
	checksTotal := 0
	checksPassing := 0
	roleOutput := ""
	for _, c := range machine.Checks {
		checksTotal += 1

		if c.Status == "passing" {
			checksPassing += 1
		}

		if c.Name == "role" && c.Status == "passing" {
			roleOutput = c.Output
		}

		updated := ""
		if c.UpdatedAt != nil {
			updated = format.RelativeTime(*c.UpdatedAt)
		}

		fields := []string{
			c.Name,
			string(c.Status),
			updated,
			c.Output,
		}
		checksRows = append(checksRows, fields)
	}

	checksSummary := ""
	if checksTotal > 0 {
		checksSummary = fmt.Sprintf("%d/%d", checksPassing, checksTotal)
	}

	// Config is nil when the machine's host isn't reporting ok. GetConfig then
	// falls back to IncompleteConfig, which can be partial or missing.
	mConfig := machine.GetConfig()
	if machine.Config == nil {
		if mConfig == nil {
			fmt.Fprintf(io.ErrOut, "Machine %s's config isn't available (host status %q); some fields are blank\n", machine.ID, machine.HostStatus)
		} else {
			fmt.Fprintf(io.ErrOut, "Only part of machine %s's config is available (host status %q); some fields may be blank\n", machine.ID, machine.HostStatus)
		}
	}

	// When -d/--display-config is set, print only the machine config as JSON and return.
	if flag.GetBool(ctx, "display-config") {
		prettyConfig, err := json.MarshalIndent(mConfig, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal machine config: %w", err)
		}
		_, _ = fmt.Fprintln(io.Out, string(prettyConfig))

		return nil
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, machine)
	}

	if mConfig == nil {
		mConfig = &fly.MachineConfig{}
	}
	// A partial config can lack the guest or some of its fields: leave unknown
	// values blank rather than showing 0.
	cpuKind, cpus, memory := "", "", ""
	if guest := mConfig.Guest; guest != nil {
		cpuKind = guest.CPUKind
		if guest.CPUs > 0 {
			cpus = fmt.Sprint(guest.CPUs)
		}
		if guest.MemoryMB > 0 {
			memory = fmt.Sprint(guest.MemoryMB)
		}
	}

	fmt.Fprintf(io.Out, "Machine ID: %s\n", machine.ID)
	fmt.Fprintf(io.Out, "Version: %s\n", machine.Version)
	fmt.Fprintf(io.Out, "State: %s\n", machine.State)
	fmt.Fprintf(io.Out, "HostStatus: %s\n", machine.HostStatus)
	fmt.Fprintf(io.Out, "\n")

	obj := [][]string{
		{
			machine.ID,
			machine.Version,
			machine.State,
			machine.ImageRefWithVersion(),
			machine.ImageRef.Digest,
			machine.Name,
			machine.PrivateIP,
			machine.Region,
			machine.ProcessGroup(),
			cpuKind,
			cpus,
			memory,
			machine.CreatedAt,
			machine.UpdatedAt,
			optJSONStrings(mConfig.Init.Entrypoint),
			optJSONStrings(mConfig.Init.Cmd),
		},
	}

	cols := []string{"ID", "Version", "State", "Image", "Image Digest", "Name", "Private IP", "Region", "Process Group", "CPU Kind", "vCPUs", "Memory", "Created", "Updated", "Entrypoint", "Command"}
	cols = append(cols, "RootFS Size")
	obj[0] = append(obj[0], rootfsUsageSummary(machine))

	if len(mConfig.Mounts) > 0 {
		cols = append(cols, "Volume")
		obj[0] = append(obj[0], mConfig.Mounts[0].Volume)
	}

	if disk := mConfig.CacheDrive; disk != nil && disk.SizeMB > 0 {
		cols = append(cols, "Cache Disk Size", "Cache Disk Path")
		target := disk.Path
		if target == "" {
			target = "raw device"
		}
		obj[0] = append(obj[0], fmt.Sprintf("%d MiB", disk.SizeMB), target)
	}

	if err = render.VerticalTable(io.Out, "VM", obj, cols...); err != nil {
		return
	}

	if mConfig.Metadata["fly-managed-postgres"] == "true" {
		obj := [][]string{
			{
				roleOutput,
			},
		}
		_ = render.VerticalTable(io.Out, "PG", obj, "Role")
	}

	checksTableTitle := fmt.Sprintf("Checks [%s]", checksSummary)
	if len(checksRows) > 0 {
		_ = render.Table(io.Out, checksTableTitle, checksRows, "Name", "Status", "Last Updated", "Output")
	}

	eventLogs := [][]string{}

	for _, event := range machine.Events {
		if event == nil {
			continue
		}
		timeInUTC := time.Unix(0, event.Timestamp*int64(time.Millisecond))
		fields := []string{
			event.Status,
			event.Type,
			event.Source,
			timeInUTC.Format(time.RFC3339Nano),
		}

		if event.Request != nil && event.Request.ExitEvent != nil {
			exitEvent := event.Request.ExitEvent
			fields = append(fields, fmt.Sprintf("exit_code=%d,oom_killed=%t,requested_stop=%t",
				exitEvent.ExitCode, exitEvent.OOMKilled, exitEvent.RequestedStop))
		}

		// This is terrible but will inform the users good enough while I build something
		// elegant like the ExitEvent above
		if event.Type == "launch" && event.Status == "created" && event.Source == "flyd" {
			fields = append(fields, "migrated=true")
		}

		eventLogs = append(eventLogs, fields)
	}
	_ = render.Table(io.Out, "Event Logs", eventLogs, "State", "Event", "Source", "Timestamp", "Info")

	if flag.GetBool(ctx, "display-config") {
		var prettyConfig []byte
		prettyConfig, err = json.MarshalIndent(mConfig, "", "  ")
		if err != nil {
			return err
		}

		fmt.Fprint(io.Out, "\nConfig:\n")
		err = quick.Highlight(io.Out, string(prettyConfig), "json", "terminal", "monokai")
		fmt.Fprintln(io.Out)
	}

	return
}
