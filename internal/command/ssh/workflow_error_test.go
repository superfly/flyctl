package ssh

import (
	"context"
	"errors"
	"fmt"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	surveyterminal "github.com/AlecAivazis/survey/v2/terminal"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/ssh"
	"github.com/superfly/graphql"
	gossh "golang.org/x/crypto/ssh"
)

type workflowSelectionClient struct {
	flapsutil.FlapsClient
	machines []*fly.Machine
	err      error
}

func (client workflowSelectionClient) ListActive(context.Context, string) ([]*fly.Machine, error) {
	return client.machines, client.err
}

// Ensure actual Machine-selection branches assign distinct fixed codes after
// successful listings, including filtered lists, target mismatches, and prompts.
func TestMachineSelectionWorkflowCodes(t *testing.T) {
	started := &fly.Machine{ID: "private-machine", Name: "private-name", State: "started", Region: "iad", Config: &fly.MachineConfig{Metadata: map[string]string{"fly_process_group": "app"}}}
	other := &fly.Machine{ID: "other-machine", State: "started", Region: "ord", Config: &fly.MachineConfig{Metadata: map[string]string{"fly_process_group": "worker"}}}
	stopped := &fly.Machine{ID: "stopped-machine", State: "stopped"}
	listErr := errors.New("private list error")
	for _, tt := range []struct {
		name       string
		machines   []*fly.Machine
		args       []string
		listErr    error
		lookup     *fly.GqlMachine
		lookupErr  error
		code       tracing.WorkflowErrorCode
		diagnostic string
		wantHint   bool
	}{
		{name: "canceled list", listErr: context.Canceled, code: tracing.WorkflowErrorCanceled, diagnostic: context.Canceled.Error()},
		{name: "expired list", listErr: context.DeadlineExceeded, code: tracing.WorkflowErrorDeadlineExceeded, diagnostic: context.DeadlineExceeded.Error()},
		{name: "coded list", listErr: tracing.WithWorkflowErrorCode(listErr, tracing.WorkflowErrorMachineList), code: tracing.WorkflowErrorMachineList, diagnostic: listErr.Error()},
		{name: "list failed", listErr: listErr, code: tracing.WorkflowErrorSSHMachineList, diagnostic: listErr.Error()},
		{name: "empty listing", code: tracing.WorkflowErrorSSHNoStartedMachines, diagnostic: "has no Machines available for SSH"},
		{name: "only stopped Machines", machines: []*fly.Machine{stopped}, code: tracing.WorkflowErrorSSHNoStartedMachines, diagnostic: "is stopped"},
		{name: "requested stopped Machine", machines: []*fly.Machine{stopped}, args: []string{"--machine", stopped.ID}, code: tracing.WorkflowErrorSSHMachineNotStarted, diagnostic: "is stopped"},
		{name: "requested missing Machine", args: []string{"--machine", "missing"}, code: tracing.WorkflowErrorSSHMachineNotFound, diagnostic: "was not found", wantHint: true},
		{name: "lookup refused as missing", args: []string{"--machine", "missing"}, lookupErr: &graphql.GraphQLError{Extensions: graphql.GraphQLErrorExtensions{Code: "NOT_FOUND"}}, code: tracing.WorkflowErrorSSHMachineLookup, diagnostic: "could not look up", wantHint: true},
		{name: "canceled target lookup", args: []string{"--machine", "missing"}, lookupErr: context.Canceled, code: tracing.WorkflowErrorCanceled, diagnostic: "could not look up"},
		{name: "target lookup failed", args: []string{"--machine", "missing"}, lookupErr: errors.New("private lookup error"), code: tracing.WorkflowErrorSSHMachineLookup, diagnostic: "could not look up"},
		{name: "target in another app", args: []string{"--machine", "missing"}, lookup: &fly.GqlMachine{App: &fly.AppCompact{Name: "other-app"}}, code: tracing.WorkflowErrorSSHMachineAppMismatch, diagnostic: "belongs to app"},
		{name: "region has no started Machines", machines: []*fly.Machine{started}, args: []string{"--region", "ord"}, code: tracing.WorkflowErrorSSHNoMachinesInRegion, diagnostic: "has no VMs in region"},
		{name: "target region mismatch", machines: []*fly.Machine{started, other}, args: []string{"--machine", started.ID, "--region", other.Region}, code: tracing.WorkflowErrorSSHMachineRegionMismatch, diagnostic: "not selected region"},
		{name: "process group empty", machines: []*fly.Machine{started}, args: []string{"--process-group", "worker"}, code: tracing.WorkflowErrorSSHNoMachinesInProcessGroup, diagnostic: "has no VMs in process group"},
		{name: "target process group mismatch", machines: []*fly.Machine{started, other}, args: []string{"--machine", started.ID, "--process-group", "worker"}, code: tracing.WorkflowErrorSSHMachineProcessGroupMismatch, diagnostic: "not selected process group"},
		{name: "target and selection flags", machines: []*fly.Machine{started}, args: []string{"--machine", started.ID, "--select"}, code: tracing.WorkflowErrorSSHSelectionFlags, diagnostic: "can't be used"},
		{name: "selection needs interactive input", machines: []*fly.Machine{started, other}, args: []string{"--select"}, code: tracing.WorkflowErrorPromptNonInteractive, diagnostic: "selecting VM"},
		{name: "successful selection", machines: []*fly.Machine{started}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			flags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
			flags.String("machine", "", "")
			flags.String("region", "", "")
			flags.String("process-group", "", "")
			flags.Bool("select", false, "")
			require.NoError(t, flags.Parse(tt.args))
			streams, _, _, _ := iostreams.Test()
			ctx := flag.NewContext(iostreams.NewContext(context.Background(), streams), flags)
			ctx = flapsutil.NewContextWithClient(ctx, workflowSelectionClient{machines: tt.machines, err: tt.listErr})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GetMachineFunc: func(context.Context, string) (*fly.GqlMachine, error) { return tt.lookup, tt.lookupErr }})
			machine, err := selectMachine(ctx, &flaps.App{Name: "private-app"})
			if tt.diagnostic == "" {
				require.NoError(t, err)
				require.Same(t, started, machine)
				return
			}
			require.ErrorContains(t, err, tt.diagnostic)
			require.Nil(t, machine)
			if tt.wantHint {
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly machine list --app private-app")
			} else {
				require.Empty(t, flyerr.GetErrorSuggestion(err))
			}
			if tt.lookupErr != nil {
				require.ErrorIs(t, err, tt.lookupErr)
			}
			require.Equal(t, tt.code, tracing.WorkflowErrorCodeFor(err))
			if tt.listErr != nil {
				require.ErrorIs(t, err, tt.listErr)
			}
		})
	}
}

// Ensure typed prompt outcomes survive wrapping; an arbitrary message mentioning
// cancellation cannot be mistaken for an explicit interruption.
func TestWorkflowPromptCodes(t *testing.T) {
	for _, tt := range []struct {
		err  error
		code tracing.WorkflowErrorCode
	}{
		{fmt.Errorf("wrapped: %w", surveyterminal.InterruptErr), tracing.WorkflowErrorInterrupted},
		{fmt.Errorf("wrapped: %w", prompt.ErrNonInteractive), tracing.WorkflowErrorPromptNonInteractive},
		{errors.New("interrupt"), tracing.WorkflowErrorSSHMachinePrompt},
	} {
		err := workflowPromptError(tt.err, tracing.WorkflowErrorSSHMachinePrompt)
		require.Equal(t, tt.err.Error(), err.Error())
		require.ErrorIs(t, err, tt.err)
		require.Equal(t, tt.code, tracing.WorkflowErrorCodeFor(err))
	}
}

type failedSSHOrganizationLookup struct {
	uiexutil.Client
	err error
}

func (client failedSSHOrganizationLookup) GetOrganization(context.Context, string) (*uiex.Organization, error) {
	return nil, client.err
}

// Ensure the command returns the original setup cause with a distinct code
// before machine selection. A canceled lookup retains its cancellation code.
func TestSSHConsolePreflightWorkflowCodes(t *testing.T) {
	private := errors.New("private response detail")
	for _, tc := range []struct {
		name           string
		appErr, orgErr error
		code           tracing.WorkflowErrorCode
		want           error
	}{
		{"app lookup", private, nil, tracing.WorkflowErrorSSHAppLookup, private},
		{"app not found", flaps.ErrFlapsNotFound, nil, tracing.WorkflowErrorSSHAppNotFound, flaps.ErrFlapsNotFound},
		{"organization lookup", nil, private, tracing.WorkflowErrorOrganizationLookup, private},
		{"canceled lookup", context.Canceled, nil, tracing.WorkflowErrorCanceled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
			flags.Bool("quiet", true, "")
			ctx := flag.NewContext(appconfig.WithName(context.Background(), "private-app"), flags)
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{})
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{GetAppFunc: func(context.Context, string) (*flaps.App, error) {
				return &flaps.App{Name: "private-app", Organization: flaps.AppOrganizationInfo{Slug: "private-org"}}, tc.appErr
			}})
			ctx = uiexutil.NewContextWithClient(ctx, failedSSHOrganizationLookup{err: tc.orgErr})
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(ctx, "cmd.ssh.console")
			err := runConsole(ctx)
			span.End()
			attrs := map[string]string{}
			for _, a := range recorder.Ended()[0].Attributes() {
				attrs[string(a.Key)] = a.Value.AsString()
			}
			step, kind := "app_lookup", "other"
			if tc.orgErr != nil {
				step = "organization_lookup"
			}
			if tc.appErr == context.Canceled {
				kind = "canceled"
			}
			require.Equal(t, map[string]string{"ssh.failure.step": step, "ssh.failure.kind": kind}, attrs)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, tc.code, tracing.WorkflowErrorCodeFor(err))
		})
	}
}

// Ensure wrapped transport failures keep their type while ambiguous causes stay distinct.
func TestConsoleFailureKinds(t *testing.T) {
	require.Equal(t, "other", consoleFailureKind(&os.PathError{Op: "open", Path: "private", Err: syscall.EACCES}))
	require.Equal(t, "network", consoleFailureKind(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.EACCES}))
	require.Equal(t, "closed", consoleFailureKind(fmt.Errorf("sensitive detail: %w", io.ErrUnexpectedEOF)))
	require.Equal(t, "multiple", consoleFailureKind(errors.Join(context.Canceled, io.EOF)))
	require.Equal(t, "other", consoleFailureKind(errors.New("private text: connection refused")))
}

// Ensure refused requests, missing exit status and remote exits remain distinct
// on the command even when the session phase is missing or redacted.
func TestConsoleFailureRemoteResults(t *testing.T) {
	for _, tc := range []struct {
		err  error
		kind string
	}{
		{fmt.Errorf("private: %w", ssh.ErrExecRejected), "exec_rejected"},
		{&gossh.ExitMissingError{}, "exit_missing"},
		{&gossh.ExitError{}, "remote_exit"},
		{errors.New(ssh.ErrExecRejected.Error()), "other"},
		{errors.Join(ssh.ErrExecRejected, io.EOF), "multiple"},
	} {
		require.Equal(t, tc.kind, consoleFailureKind(tc.err))
	}
}

// Ensure only live refusals report the states within the requested SSH scope,
// without leaking API values or treating the first suggestion as the full list.
func TestSSHSelectionRefusalTrace(t *testing.T) {
	started := &fly.Machine{ID: "running", Region: "iad", State: fly.MachineStateStarted}
	stopped := &fly.Machine{ID: "target", Region: "ord", State: fly.MachineStateStopped}
	starting := &fly.Machine{ID: "other", Region: "ord", State: "starting"}
	for _, tc := range []struct {
		name     string
		machines []*fly.Machine
		args     []string
		code     tracing.WorkflowErrorCode
		state    string
	}{
		{"empty", nil, nil, tracing.WorkflowErrorSSHNoStartedMachines, "empty"},
		{"region", []*fly.Machine{started, stopped}, []string{"--region", "ord"}, tracing.WorkflowErrorSSHNoStartedMachines, "stopped"},
		{"mixed", []*fly.Machine{stopped, starting}, nil, tracing.WorkflowErrorSSHNoStartedMachines, "mixed"},
		{"explicit", []*fly.Machine{started, stopped, starting}, []string{"--machine", "other"}, tracing.WorkflowErrorSSHMachineNotStarted, "starting"},
		{"unreachable", []*fly.Machine{{State: "stopped", HostStatus: fly.HostStatusUnreachable}}, nil, tracing.WorkflowErrorSSHNoStartedMachines, "unconfirmed"},
		{"unrecognized", []*fly.Machine{{State: "private-state"}}, nil, tracing.WorkflowErrorSSHNoStartedMachines, "other"},
		{"empty region", []*fly.Machine{started}, []string{"--region", "ord"}, tracing.WorkflowErrorSSHNoMachinesInRegion, ""},
		{"success", []*fly.Machine{stopped, started}, nil, tracing.WorkflowErrorUnknown, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := newConsole()
			require.NoError(t, cmd.ParseFlags(tc.args))
			streams, _, _, _ := iostreams.Test()
			ctx := flag.NewContext(iostreams.NewContext(t.Context(), streams), cmd.Flags())
			ctx = flapsutil.NewContextWithClient(ctx, workflowSelectionClient{machines: tc.machines})
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(ctx, "select_machine")
			got, err := selectMachine(ctx, &flaps.App{Name: "private-app"})
			span.End()
			if tc.code == tracing.WorkflowErrorUnknown {
				require.NoError(t, err)
				require.Same(t, started, got)
			} else {
				require.Nil(t, got)
				require.Equal(t, tc.code, tracing.WorkflowErrorCodeFor(err))
			}
			attrs := recorder.Ended()[0].Attributes()
			if tc.state == "" {
				require.Empty(t, attrs)
			} else {
				require.Len(t, attrs, 1)
				require.Equal(t, "ssh.selection.refused_state", string(attrs[0].Key))
				require.Equal(t, tc.state, attrs[0].Value.AsString())
			}
		})
	}
}

// Ensure failed connections and sessions retain the target source without
// exporting an address, even when the command is the only recorded span.
func TestConsoleFailureTarget(t *testing.T) {
	for _, tc := range []struct {
		step string
		args []string
		want string
	}{
		{"connect_ssh", nil, "selected_machine"},
		{"open_session", []string{"--machine", "private-id"}, "selected_machine"},
		{"connect_ssh", []string{"--address", "private-host"}, "explicit"},
		{"open_session", []string{"private-host"}, "explicit"},
	} {
		flags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
		flags.String("address", "", "")
		flags.String("machine", "", "")
		require.NoError(t, flags.Parse(tc.args))
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		ctx, span := provider.Tracer("test").Start(flag.NewContext(context.Background(), flags), "cmd.ssh.console")
		cause := fmt.Errorf("private: %w", syscall.ECONNRESET)
		require.Same(t, cause, consoleFailure(ctx, tc.step, cause))
		span.End()
		attrs := map[string]string{}
		for _, a := range recorder.Ended()[0].Attributes() {
			attrs[string(a.Key)] = a.Value.AsString()
		}
		require.Equal(t, map[string]string{
			"ssh.failure.target": tc.want, "ssh.failure.step": tc.step, "ssh.failure.kind": "reset",
		}, attrs)
	}
}

// Ensure the same noninteractive workflow error distinguishes the two prompts
// without exposing the command, target names, filter values or identifiers.
func TestSSHSelectionPromptTrace(t *testing.T) {
	app := &flaps.App{Name: "private-app"}
	first := &fly.Machine{ID: "private-vm", Region: "iad", State: "started", Config: &fly.MachineConfig{
		Metadata:   map[string]string{"fly_process_group": "private-group"},
		Containers: []*fly.ContainerConfig{{Name: "private-app"}, {Name: "private-sidecar"}},
	}}
	other := &fly.Machine{ID: "private-other", Region: "ord", State: "started", Config: &fly.MachineConfig{}}
	for _, tc := range []struct {
		name                   string
		args                   []string
		prompt, mode, machines string
		code                   tracing.WorkflowErrorCode
	}{
		{"two machines", []string{"--select", "--pty", "-C", "private command", "--container", "private-name"}, "machine", "exec", "many", tracing.WorkflowErrorPromptNonInteractive},
		{"two containers", []string{"--select", "--region", "iad", "--process-group", "private-group"}, "container", "shell", "one", tracing.WorkflowErrorPromptNonInteractive},
		{"empty filter", []string{"--select", "--region", "ams", "--no-container"}, "", "shell", "zero", tracing.WorkflowErrorSSHNoMachinesInRegion},
		{"flag conflict", []string{"--select", "--machine", "private-vm"}, "", "shell", "", tracing.WorkflowErrorSSHSelectionFlags},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newConsole()
			require.NoError(t, cmd.ParseFlags(tc.args))
			streams, _, _, _ := iostreams.Test()
			ctx := flag.NewContext(iostreams.NewContext(t.Context(), streams), cmd.Flags())
			ctx = flapsutil.NewContextWithClient(ctx, workflowSelectionClient{machines: []*fly.Machine{first, other}})
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(ctx, "workflow.select_machine")
			_, _, err := lookupAddressAndContainer(ctx, nil, nil, app, true)
			span.End()
			require.Equal(t, tc.code, tracing.WorkflowErrorCodeFor(err))
			attrs := map[string]any{}
			for _, a := range recorder.Ended()[0].Attributes() {
				attrs[string(a.Key)] = a.Value.AsInterface()
			}
			want := map[string]any{
				"ssh.selection.mode": tc.mode, "ssh.selection.select": true, "ssh.selection.can_prompt": false,
				"ssh.selection.pty_requested": tc.mode == "exec", "ssh.selection.machine_specified": tc.code == tracing.WorkflowErrorSSHSelectionFlags,
				"ssh.selection.container_specified": tc.prompt == "machine", "ssh.selection.no_container": tc.machines == "zero",
				"ssh.selection.region_filter": tc.prompt == "container" || tc.machines == "zero", "ssh.selection.process_group_filter": tc.prompt == "container",
			}
			if tc.machines != "" {
				want["ssh.selection.machine_choices"] = tc.machines
			}
			if tc.prompt != "" {
				want["ssh.selection.prompt"] = tc.prompt
			}
			if tc.prompt == "container" {
				want["ssh.selection.container_choices"] = "many"
			}
			require.Equal(t, want, attrs)
		})
	}
}
