package ssh

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	surveyterminal "github.com/AlecAivazis/survey/v2/terminal"
	"github.com/docker/docker/pkg/ioutils"
	"github.com/mattn/go-colorable"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/ip"
	"github.com/superfly/flyctl/ssh"
	"github.com/superfly/flyctl/terminal"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	gossh "golang.org/x/crypto/ssh"
)

func stdArgsSSH(cmd *cobra.Command) {
	flag.Add(cmd,
		flag.Org(),
		flag.App(),
		flag.AppConfig(),
		flag.String{
			Name:        "machine",
			Default:     "",
			Description: "Run the console in the existing machine with the specified ID",
		},
		flag.Bool{
			Name:        "select",
			Shorthand:   "s",
			Default:     false,
			Description: "select available instances",
		},
		flag.Region(),
		flag.Bool{
			Name:        "quiet",
			Shorthand:   "q",
			Description: "Don't print progress indicators for WireGuard",
		},
		flag.String{
			Name:        "address",
			Shorthand:   "A",
			Description: "Address of VM to connect to",
		},
		flag.String{
			Name:        "container",
			Description: "Container to connect to",
		},
		flag.Bool{
			Name:        "no-container",
			Description: "Connect to the machine itself rather than to one of its containers",
		},
		flag.Bool{
			Name:        "pty",
			Description: "Allocate a pseudo-terminal (default: on when no command is provided)",
			Aliases:     []string{"tty"},
		},
		flag.String{
			Name:        "user",
			Shorthand:   "u",
			Description: "Unix username to connect as",
			Default:     DefaultSshUsername,
		},
		flag.ProcessGroup(""),
	)
}

func quiet(ctx context.Context) bool {
	return flag.GetBool(ctx, "quiet")
}

func lookupAddressAndContainer(ctx context.Context, cli interface {
	WaitForDNS(context.Context, agent.Dialer, string, string, string) error
}, dialer agent.Dialer, app *flaps.App, console bool) (addr string, container string, err error) {
	if console {
		recordSelectionRequest(ctx)
	}
	selectedMachine, err := selectMachine(ctx, app)
	if err != nil {
		return "", "", err
	}

	container, err = selectContainer(ctx, selectedMachine)
	if err != nil {
		return "", "", err
	}

	explicitAddress := flag.GetString(ctx, "address")
	addr = explicitAddress
	if addr == "" {
		if console && len(flag.Args(ctx)) != 0 {
			addr = flag.Args(ctx)[0]
		} else {
			addr = selectedMachine.PrivateIP
		}
	}
	if strings.Contains(addr, "://") {
		return "", "", tracing.WithWorkflowErrorCode(errors.New("invalid SSH address: expected a hostname or IP address"), tracing.WorkflowErrorSSHAddressInvalid)
	}
	if explicitAddress == "" && !ip.IsV6(addr) {
		if err := cli.WaitForDNS(ctx, dialer, app.Organization.Slug, addr, flapsutil.NetworkName(app)); err != nil {
			captureError(ctx, err, app)

			return "", "", tracing.WithWorkflowErrorFallback(errors.Wrapf(err, "host unavailable at %s", addr), tracing.WorkflowErrorSSHDNS)
		}
	}

	return
}

func newConsole() *cobra.Command {
	const (
		short = `Open a shell or run a command on a Machine over SSH`
		long  = `Open an interactive shell on one of the app's started Machines, or run a
single command with ` + "`--command`" + `. A shell gets a pseudo-terminal, also when
the command is just sh or bash; any other command does not unless you pass
` + "`--pty`" + `. You connect as root unless you set ` + "`--user`" + `. With
` + "`--command`" + `, fly exits with the command's exit status.

By default the first started Machine is used (filtered by ` + "`--region`" + `
or ` + "`--process-group`" + ` if set). Pick one with ` + "`--machine`" + `, or choose
from a list with ` + "`--select`" + `. On a Machine with several containers,
the first is used unless you pass ` + "`--container`" + ` or ` + "`--select`" + `.
To connect to another address, pass it as the argument or with
` + "`--address`" + `. A started Machine is still selected first, so the app
needs one, and the container comes from that Machine.`
		usage = "console"
	)

	cmd := command.New(usage, short, long, runConsole, command.RequireFlapsSession, command.RequireAppName)

	cmd.Args = consoleArgs

	stdArgsSSH(cmd)
	flag.Add(cmd, flag.String{
		Name:        "command",
		Shorthand:   "C",
		Default:     "",
		Description: `Run a command directly on the Machine. For shell syntax, use -C "sh -c 'id; ls'".`,
	})

	return cmd
}

func consoleArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 || !cmd.Flags().Changed("command") {
		return cobra.MaximumNArgs(1)(cmd, args)
	}

	if len(args) == 1 {
		address := args[0]
		// A bare word can be the positional hostname, even after -C.
		if !strings.ContainsAny(address, "\"'();:") && strings.IndexFunc(address, unicode.IsSpace) < 0 {
			return nil
		}
		if _, err := netip.ParseAddr(address); err == nil {
			return nil
		}
	}

	return errors.New("unexpected positional argument with --command: the shell may have split the remote command; pass the entire -C value as one quoted argument")
}

// SessionTarget selects where a session runs on the remote machine.
type SessionTarget = ssh.SessionTarget

func captureError(ctx context.Context, err error, app *flaps.App) {
	// Closing a session is the outcome here whatever else failed with it.
	// The shared filter is stricter about a cancellation inside a combined
	// error, for the sake of deploys.
	if errors.Is(err, context.Canceled) {
		return
	}

	// Don't downgrade a joined failure just because one part was rejected.
	var opts []sentry.CaptureOption
	for e := err; e != nil; e = errors.Unwrap(e) {
		if e == ssh.ErrExecRejected {
			// The server refused exec but didn't say why. Keep the event.
			opts = append(opts, sentry.AsWarning, sentry.WithFingerprint("ssh-console", "exec-rejected"))
		}
		if _, ok := e.(*gossh.ExitMissingError); ok {
			opts = append(opts, sentry.WithFingerprint("ssh-console", "missing-exit-status"))
		}
	}

	sentry.CaptureExceptionWithFlapsAppInfo(ctx, err, "ssh-console", app, opts...)
}

func runConsole(ctx context.Context) error {
	client := flyutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)

	if !quiet(ctx) {
		terminal.Debugf("Retrieving app info for %s\n", appName)
	}

	setupCtx, finishSetup := tracing.StartWorkflowPhase(ctx, "prepare_connection")
	app, err := flapsutil.GetInitialApp(tracing.WithHTTPAttemptCounter(setupCtx), appName)
	if err != nil {
		code := tracing.WorkflowErrorSSHAppLookup
		if errors.Is(err, flaps.ErrFlapsNotFound) {
			code = tracing.WorkflowErrorSSHAppNotFound
		}
		err = tracing.WithWorkflowErrorFallback(fmt.Errorf("get app: %w", command.AppLookupError(ctx, appName, err)), code)
		finishSetup(err)

		return consoleFailure(ctx, "app_lookup", command.WithLookupTimeout(ctx, "app", err))
	}

	org, err := uiexutil.AppOrganization(setupCtx, app)
	if err != nil {
		err = tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorOrganizationLookup)
		finishSetup(err)

		return consoleFailure(ctx, "organization_lookup", command.WithLookupTimeout(ctx, "organization", err))
	}

	agentclient, dialer, err := agent.BringUpAgentForOrg(setupCtx, client, app.Organization.Slug, org, flapsutil.NetworkName(app), quiet(ctx))
	finishSetup(err)
	if err != nil {
		return consoleFailure(ctx, "agent_setup", err)
	}

	var container string
	addr, err := tracing.WorkflowStep(ctx, "select_machine", func(ctx context.Context) (string, error) {
		address, selectedContainer, err := lookupAddressAndContainer(ctx, agentclient, dialer, app, true)
		container = selectedContainer

		return address, err
	})
	if err != nil {
		return consoleFailure(ctx, "select_machine", err)
	}

	// TODO: eventually remove the exception for sh and bash.
	cmd := flag.GetString(ctx, "command")
	allocPTY := cmd == "" || flag.GetBool(ctx, "pty")
	if !allocPTY && (cmd == "sh" || cmd == "/bin/sh" || cmd == "bash" || cmd == "/bin/bash") {
		terminal.Warn(
			"Allocating a pseudo-terminal since the command provided is a shell. " +
				"This behavior will change in the future; please use --pty explicitly if this is what you want.",
		)
		allocPTY = true
	}

	ctx = tracing.WithSSHSession(ctx, cmd != "", allocPTY, flag.GetBool(ctx, "no-container"), container != "")
	params := &ConnectParams{
		Ctx:            ctx,
		Org:            org,
		Dialer:         dialer,
		Username:       flag.GetString(ctx, "user"),
		DisableSpinner: quiet(ctx),
		Container:      container,
		Machine:        flag.GetBool(ctx, "no-container"),
		AppNames:       []string{app.Name},
	}
	sshc, err := tracing.WorkflowStep(ctx, "connect_ssh", func(ctx context.Context) (*ssh.Client, error) {
		params.Ctx = ctx

		trace.SpanFromContext(ctx).SetAttributes(attribute.String("ssh.connect.target", consoleTarget(ctx)))
		return Connect(params, addr)
	})
	if err != nil {
		captureError(ctx, err, app)

		return consoleFailure(ctx, "connect_ssh", err)
	}

	target := SessionTarget{Container: params.Container, Machine: params.Machine}

	if err := Console(ctx, sshc, cmd, allocPTY, target); err != nil {
		captureError(ctx, err, app)

		return relayRemoteExit(consoleFailure(ctx, "open_session", err))
	}

	return nil
}

// relayRemoteExit turns a remote command's non-zero exit status into flyctl's
// own exit status, the way ssh does. The command has already written its own
// output, so there is nothing to add, and scripts and coding agents get the
// status the command exited with instead of a 1 and an "Error:" line.
// Anything else, such as a dropped connection, stays an error.
func relayRemoteExit(err error) error {
	var exitErr *gossh.ExitError
	if !errors.As(err, &exitErr) {
		return err
	}

	code := exitErr.ExitStatus()
	if code <= 0 || code > 255 {
		code = 255
	}

	return &flyerr.ExitCodeError{Code: code}
}

func Console(ctx context.Context, sshClient *ssh.Client, cmd string, allocPTY bool, target SessionTarget) (err error) {
	ctx, finishSession := tracing.StartWorkflowPhase(ctx, "open_session")
	defer func() { finishSession(err) }()
	cleanup, setupErr := setupConsole(allocPTY)
	setupErr = tracing.WithWorkflowErrorFallback(setupErr, tracing.WorkflowErrorSSHLocalTerminal)
	if cleanup != nil {
		defer cleanup()
	}

	sessIO := &ssh.SessionIO{
		Stdin: os.Stdin,
		// "colorable" package should be used after the console setup performed above.
		// Otherwise, virtual terminal emulation provided by the package will break UTF-8 encoding.
		// If flyctl targets Windows 10+ only then we can avoid using this package at all
		// because Windows 10+ already provides virtual terminal support.
		Stdout:   ioutils.NewWriteCloserWrapper(colorable.NewColorableStdout(), func() error { return nil }),
		Stderr:   ioutils.NewWriteCloserWrapper(colorable.NewColorableStderr(), func() error { return nil }),
		AllocPTY: allocPTY,
		TermEnv:  determineTermEnv(),
		OnStarted: func() {
			finishSession(setupErr)
			if setupErr == nil {
				tracing.FinishWorkflow(ctx)
			}
		},
	}

	if err := sshClient.Shell(ctx, sessIO, cmd, target); err != nil {
		return errors.Wrap(err, "ssh shell")
	}

	return setupErr
}

// findRequestedMachine resolves the --machine flag against the app's active
// machines, distinguishing a missing Machine from one in another app.
func findRequestedMachine(ctx context.Context, appName, machineID string, machines []*fly.Machine) (*fly.Machine, error) {
	for _, m := range machines {
		if m.ID == machineID {
			return m, nil
		}
	}

	// Not in this app's active machines. Ask the API whether it belongs to a
	// different app. Anything else (including a destroyed machine in this app)
	// is reported as not found.
	gqlMachine, err := flyutil.ClientFromContext(ctx).GetMachine(ctx, machineID)
	if err == nil && gqlMachine != nil && gqlMachine.App != nil && gqlMachine.App.Name != "" && gqlMachine.App.Name != appName {
		return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("machine %s belongs to app %s, not selected app %s", machineID, gqlMachine.App.Name, appName), tracing.WorkflowErrorSSHMachineAppMismatch)
	}
	if err != nil {
		terminal.Debugf("looking up machine %s: %v\n", machineID, err)
		lookupErr := fmt.Errorf("could not look up machine %s for app %s: %w", machineID, appName, err)
		if command.IsLookupNotFound(err) {
			lookupErr = command.WithMachineLookupSuggestion(ctx, appName, lookupErr)
		}

		return nil, tracing.WithWorkflowErrorFallback(lookupErr, tracing.WorkflowErrorSSHMachineLookup)
	}

	lookupErr := fmt.Errorf("machine %s was not found in the active Machines listed for app %s", machineID, appName)

	return nil, tracing.WithWorkflowErrorCode(command.WithMachineLookupSuggestion(ctx, appName, lookupErr), tracing.WorkflowErrorSSHMachineNotFound)
}

func selectMachine(ctx context.Context, app *flaps.App) (*fly.Machine, error) {
	client := flapsutil.ClientFromContext(ctx)
	machines, listErr := client.ListActive(ctx, app.Name)
	if listErr == nil {
		selected, err := selectListedMachine(ctx, app, machines, trace.SpanFromContext(ctx))
		if err != nil && tracing.WorkflowErrorCodeFor(err) == tracing.WorkflowErrorSSHMachineLookup {
			trace.SpanFromContext(ctx).SetAttributes(attribute.String("ssh.machine_lookup.result", "graphql_error"))
		}
		return selected, err
	}
	// Flaps exposes different rate-limit messages for local and multi-region lists.
	// The interactive picker needs role checks, which summary rows omit.
	var apiErr *flaps.FlapsError
	if flag.GetBool(ctx, "select") || !errors.As(listErr, &apiErr) || apiErr.ResponseStatusCode != 429 ||
		(apiErr.Error() != "rate limited" && apiErr.Error() != "resource_exhausted: rate limit exceeded") {
		return nil, tracing.WithWorkflowErrorFallback(listErr, tracing.WorkflowErrorSSHMachineList)
	}
	machines, err := client.List(ctx, app.Name, "summary=true")
	if err != nil {
		return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHMachineList)
	}
	machines = lo.Filter(machines, func(m *fly.Machine, _ int) bool {
		return m != nil && m.GetConfig() != nil && m.IsActive() && !m.IsReleaseCommandMachine() && !m.IsFlyAppsConsole()
	})
	selectedMachine, err := selectListedMachine(ctx, app, machines, nil)
	if err != nil {
		// These outcomes do not depend on the cached row's live state.
		switch tracing.WorkflowErrorCodeFor(err) {
		case tracing.WorkflowErrorSSHMachineAppMismatch, tracing.WorkflowErrorCanceled, tracing.WorkflowErrorDeadlineExceeded, tracing.WorkflowErrorInterrupted:
			return nil, err
		}

		// A missing or stopped summary row cannot establish the live Machine state.
		return nil, tracing.WithWorkflowErrorFallback(listErr, tracing.WorkflowErrorSSHMachineList)
	}
	current, err := getMachineAfterRateLimit(ctx, client, app.Name, selectedMachine.ID)
	if err != nil {
		return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSSHMachineLookup)
	}
	if current == nil || current.ID != selectedMachine.ID || selectedMachine.InstanceID == "" || current.InstanceID != selectedMachine.InstanceID ||
		current.State != "started" || current.Region != selectedMachine.Region || current.Config == nil ||
		current.ProcessGroup() != selectedMachine.ProcessGroup() || current.IsReleaseCommandMachine() || current.IsFlyAppsConsole() {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("ssh.machine_lookup.result", "summary_mismatch"))
		return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("could not confirm the current state of machine %s", selectedMachine.ID), tracing.WorkflowErrorSSHMachineLookup)
	}

	return current, nil
}

func getMachineAfterRateLimit(ctx context.Context, client flapsutil.FlapsClient, appName, machineID string) (*fly.Machine, error) {
	var current *fly.Machine
	var err error
	for attempt := range 3 {
		current, err = client.Get(ctx, appName, machineID)
		span := trace.SpanFromContext(ctx)
		span.SetAttributes(attribute.Int("ssh.machine_lookup.confirmation_attempts", attempt+1))
		var apiErr *flaps.FlapsError
		if err == nil {
			return current, nil
		}
		hasStatus := errors.As(err, &apiErr) && apiErr.ResponseStatusCode >= 100 && apiErr.ResponseStatusCode <= 599
		if attempt == 2 || !hasStatus || apiErr.ResponseStatusCode != 429 {
			// Intermediate 429s must not look like the returned response.
			span.SetAttributes(attribute.String("ssh.machine_lookup.result", "confirmation_error"))
			if hasStatus {
				span.SetAttributes(attribute.Int("ssh.machine_lookup.http_status_code", apiErr.ResponseStatusCode))
			}
			return current, err
		}

		delay := time.Duration(1<<attempt) * 500 * time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			span.SetAttributes(attribute.String("ssh.machine_lookup.result", "backoff_interrupted"))
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	return current, err
}

// Record only the matching inventory. The first recovery example need not
// represent all candidates, and API state strings are not safe trace labels.
func recordSelectionRefusal(span trace.Span, machines []*fly.Machine) {
	if span == nil || !span.IsRecording() {
		return
	}
	state := "empty"
	for _, m := range machines {
		next := "other"
		if m.HostStatus == fly.HostStatusUnreachable || m.HostStatus == fly.HostStatusUnknown {
			next = "unconfirmed"
		} else {
			switch m.State {
			case fly.MachineStateStopped, fly.MachineStateSuspended, fly.MachineStateCreated, "starting", "stopping", "failed":
				next = m.State
			}
		}
		if state != "empty" && state != next {
			state = "mixed"
			break
		}
		state = next
	}
	span.SetAttributes(attribute.String("ssh.selection.refused_state", state))
}

// Only pass a live span for ListActive. A cached summary cannot confirm a refusal.
func selectListedMachine(ctx context.Context, app *flaps.App, machines []*fly.Machine, liveSpan trace.Span) (*fly.Machine, error) {
	out := iostreams.FromContext(ctx).Out
	var err error
	machineID := flag.GetString(ctx, "machine")
	var selectedMachine *fly.Machine

	if flag.GetBool(ctx, "select") && flag.IsSpecified(ctx, "machine") {
		return nil, tracing.WithWorkflowErrorCode(errors.New("--machine can't be used with -s/--select"), tracing.WorkflowErrorSSHSelectionFlags)
	}
	if machineID != "" {
		selectedMachine, err = findRequestedMachine(ctx, app.Name, machineID, machines)
		if err != nil {
			return nil, err
		}
	}

	if len(machines) == 0 {
		recordMachineChoices(ctx, liveSpan, 0)
		recordSelectionRefusal(liveSpan, nil)
		return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("app %s has no Machines available for SSH. Check with `fly machine list -a %s`. Deploy the app or create a Machine matching your selection, then retry your command", app.Name, app.Name), tracing.WorkflowErrorSSHNoStartedMachines)
	}

	if region := flag.GetRegion(ctx); region != "" {
		machines = lo.Filter(machines, func(m *fly.Machine, _ int) bool {
			return m.Region == region
		})
		if len(machines) < 1 {
			recordMachineChoices(ctx, liveSpan, 0)
			return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("app %s has no VMs in region %q. Check `fly machine list -a %s`", app.Name, region, app.Name), tracing.WorkflowErrorSSHNoMachinesInRegion)
		}
		if selectedMachine != nil && selectedMachine.Region != region {
			return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("machine %s is in region %s, not selected region %s", machineID, selectedMachine.Region, region), tracing.WorkflowErrorSSHMachineRegionMismatch)
		}
	}

	if group := flag.GetProcessGroup(ctx); group != "" {
		machines = lo.Filter(machines, func(m *fly.Machine, _ int) bool {
			return m.ProcessGroup() == group
		})
		if len(machines) < 1 {
			recordMachineChoices(ctx, liveSpan, 0)
			return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("app %s has no VMs in process group %q matching your selection. Check `fly machine list -a %s`", app.Name, group, app.Name), tracing.WorkflowErrorSSHNoMachinesInProcessGroup)
		}
		if selectedMachine != nil && selectedMachine.ProcessGroup() != group {
			if selectedMachine.ProcessGroup() == "" {
				return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("machine %s has no process group, not selected process group %s", machineID, group), tracing.WorkflowErrorSSHMachineProcessGroupMismatch)
			}
			return nil, tracing.WithWorkflowErrorCode(fmt.Errorf("machine %s is in process group %s, not selected process group %s", machineID, selectedMachine.ProcessGroup(), group), tracing.WorkflowErrorSSHMachineProcessGroupMismatch)
		}
	}

	if selectedMachine != nil {
		if selectedMachine.State != fly.MachineStateStarted {
			recordSelectionRefusal(liveSpan, []*fly.Machine{selectedMachine})
			return nil, tracing.WithWorkflowErrorCode(errors.New(machineRecoveryHint(ctx, app.Name, selectedMachine)), tracing.WorkflowErrorSSHMachineNotStarted)
		}
		return selectedMachine, nil
	}

	started := lo.Filter(machines, func(m *fly.Machine, _ int) bool {
		return m.State == fly.MachineStateStarted
	})
	recordMachineChoices(ctx, liveSpan, len(started))
	if len(started) == 0 {
		recordSelectionRefusal(liveSpan, machines)
		hint := machineRecoveryHint(ctx, app.Name, machines[0])
		if len(machines) > 1 {
			hint = fmt.Sprintf("no matching Machine is started. Check `fly machine list -a %s` to choose a target. For example, %s", app.Name, hint)
		}

		return nil, tracing.WithWorkflowErrorCode(errors.New(hint), tracing.WorkflowErrorSSHNoStartedMachines)
	}
	if !flag.GetBool(ctx, "select") {
		if len(started) > 1 {
			fmt.Fprintf(out, "No machine specified, using %s in region %s\n", started[0].ID, started[0].Region)
		}
		return started[0], nil
	}
	if len(started) == 1 {
		fmt.Fprintf(out, "Only one machine available, selecting %s in region %s\n", started[0].ID, started[0].Region)
		return started[0], nil
	}

	var namesWithRegion []string
	multipleGroups := len(lo.UniqBy(started, func(m *fly.Machine) string { return m.ProcessGroup() })) > 1

	for _, machine := range started {
		nameWithRegion := fmt.Sprintf("%s: %s %s %s", machine.Region, machine.ID, machine.PrivateIP, machine.Name)

		role := ""
		for _, check := range machine.Checks {
			if check.Name == "role" {
				if check.Status == fly.Passing {
					role = check.Output
				} else {
					role = "error"
				}
			}
		}

		if role != "" {
			nameWithRegion += fmt.Sprintf(" (%s)", role)
		}

		if multipleGroups {
			nameWithRegion += fmt.Sprintf(" (%s)", machine.ProcessGroup())
		}
		namesWithRegion = append(namesWithRegion, nameWithRegion)
	}

	var selected int
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("ssh.selection.prompt", "machine"))
	if err := prompt.Select(ctx, &selected, "Select VM:", "", namesWithRegion...); err != nil {
		if prompt.IsNonInteractive(err) {
			err = prompt.NonInteractiveError("--select needs a terminal to pick a machine: pass --machine <id> instead (fly machine list shows IDs)")
		}

		return nil, fmt.Errorf("selecting VM: %w", workflowPromptError(err, tracing.WorkflowErrorSSHMachinePrompt))
	}

	return started[selected], nil
}

func workflowPromptError(err error, code tracing.WorkflowErrorCode) error {
	switch {
	case errors.Is(err, surveyterminal.InterruptErr):
		code = tracing.WorkflowErrorInterrupted
	case errors.Is(err, prompt.ErrNonInteractive):
		code = tracing.WorkflowErrorPromptNonInteractive
	}

	return tracing.WithWorkflowErrorCode(err, code)
}

// selectContainer selects a container from the machine's config.
func selectContainer(ctx context.Context, machine *fly.Machine) (container string, err error) {
	container = flag.GetString(ctx, "container")

	// --no-container asks for the machine itself, so there is nothing to select.
	if flag.GetBool(ctx, "no-container") {
		if container != "" {
			return "", tracing.WithWorkflowErrorCode(errors.New("--container and --no-container are mutually exclusive"), tracing.WorkflowErrorSSHContainerFlags)
		}

		return "", nil
	}

	// Config is nil when the machine's host isn't reporting ok. IncompleteConfig
	// may still list the containers, but it can be partial, so it's only used
	// to pick a default: a named container is never rejected because of it.
	if machine.Config == nil && container != "" {
		// The name can't be checked reliably: pass it through and let the SSH
		// server decide.
		return container, nil
	}

	cfg := machine.GetConfig()
	if cfg == nil {
		// Nothing is known about this machine's containers. The session names no
		// container, so the SSH server connects to its default target.
		if flag.GetBool(ctx, "select") {
			fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Couldn't read the containers of machine %s, connecting to its default target\n", machine.ID)
		}

		return "", nil
	}
	containers := cfg.Containers
	if flag.GetBool(ctx, "select") && container == "" && machine.Config != nil {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("ssh.selection.container_choices", choiceCount(len(containers))))
	}

	if len(containers) == 0 {
		if container == "" {
			return "", nil
		} else {
			return "", tracing.WithWorkflowErrorCode(fmt.Errorf("no containers found for machine %s", machine.ID), tracing.WorkflowErrorSSHContainerNotFound)
		}
	} else if len(containers) == 1 {
		if container == "" || container == containers[0].Name {
			return containers[0].Name, nil
		} else {
			return "", tracing.WithWorkflowErrorCode(fmt.Errorf("container named %s is not present in machine %s, try running with --select to see a list", container, machine.ID), tracing.WorkflowErrorSSHContainerNotFound)
		}
	} else {
		var availableContainers []string
		for _, c := range containers {
			availableContainers = append(availableContainers, c.Name)
		}

		if container == "" {
			selected := 0
			if len(availableContainers) > 1 {
				if flag.GetBool(ctx, "select") {
					trace.SpanFromContext(ctx).SetAttributes(attribute.String("ssh.selection.prompt", "container"))
					if err = prompt.Select(ctx, &selected, "Select container:", "", availableContainers...); err != nil {
						if prompt.IsNonInteractive(err) {
							err = prompt.NonInteractiveError(fmt.Sprintf("--select needs a terminal to pick a container: pass --container <name> instead (machine %s has %s)", machine.ID, strings.Join(availableContainers, ", ")))
						}

						return "", fmt.Errorf("selecting container: %w", workflowPromptError(err, tracing.WorkflowErrorSSHContainerPrompt))
					}
				} else {
					fmt.Printf("No container specified, using %s\n", availableContainers[0])
				}
			}

			return availableContainers[selected], nil
		} else {
			if slices.Contains(availableContainers, container) {
				return container, nil
			} else {
				return "", tracing.WithWorkflowErrorCode(fmt.Errorf("container named %s is not present in machine %s, try running with --select to see a list", container, machine.ID), tracing.WorkflowErrorSSHContainerNotFound)
			}
		}
	}

}

const defaultTermEnv = "xterm"

func determineTermEnv() string {
	switch runtime.GOOS {
	case "aix":
		return determineTermEnvFromLocalEnv()
	case "darwin":
		return determineTermEnvFromLocalEnv()
	case "dragonfly":
		return determineTermEnvFromLocalEnv()
	case "freebsd":
		return determineTermEnvFromLocalEnv()
	case "illumos":
		return determineTermEnvFromLocalEnv()
	case "linux":
		return determineTermEnvFromLocalEnv()
	case "netbsd":
		return determineTermEnvFromLocalEnv()
	case "openbsd":
		return determineTermEnvFromLocalEnv()
	case "solaris":
		return determineTermEnvFromLocalEnv()
	default:
		return defaultTermEnv
	}
}

func determineTermEnvFromLocalEnv() string {
	if term := os.Getenv("TERM"); term != "" {
		return term
	} else {
		return defaultTermEnv
	}
}
