package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent/agenttest"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func sshFlagContext(t *testing.T, args ...string) (context.Context, *bytes.Buffer) {
	t.Helper()

	fs := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
	fs.String("address", "", "")
	fs.String("container", "", "")
	fs.Bool("no-container", false, "")
	fs.Bool("select", false, "")

	require.NoError(t, fs.Parse(args))

	io, _, _, errOut := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)

	return flag.NewContext(ctx, fs), errOut
}

// Ensure container selection preserves existing diagnostics and records only a
// fixed reason code when rejecting a target or conflicting flags.
func TestSelectContainer(t *testing.T) {
	withContainers := &fly.Machine{
		ID: "3d8d9d16f14683",
		Config: &fly.MachineConfig{
			Containers: []*fly.ContainerConfig{
				{Name: "app"},
				{Name: "sidecar"},
			},
		},
	}

	withoutContainers := &fly.Machine{
		ID:     "9080e6e2f24d83",
		Config: &fly.MachineConfig{},
	}
	// Config is nil when the host isn't reporting ok; IncompleteConfig still
	// carries the containers.
	withIncompleteConfig := &fly.Machine{
		ID:         "4d891de2f66587",
		HostStatus: fly.HostStatusUnknown,
		IncompleteConfig: &fly.MachineConfig{
			Containers: []*fly.ContainerConfig{
				{Name: "app"},
				{Name: "sidecar"},
			},
		},
	}
	withoutConfig := &fly.Machine{ID: "e2865013b10d86"}

	for _, tc := range []struct {
		name      string
		machine   *fly.Machine
		args      []string
		expect    string
		expectErr string
		expectOut string
	}{
		{
			name:      "defaults to the first container",
			machine:   withContainers,
			expect:    "app",
			expectOut: "No container specified, using app\n",
		},
		{
			name:    "named container",
			machine: withContainers,
			args:    []string{"--container", "sidecar"},
			expect:  "sidecar",
		},
		{
			// The machine itself, so there is no container to select.
			name:    "no container",
			machine: withContainers,
			args:    []string{"--no-container"},
			expect:  "",
		},
		{
			name:      "no container with a named container",
			machine:   withContainers,
			args:      []string{"--no-container", "--container", "app"},
			expectErr: "--container and --no-container are mutually exclusive",
		},
		{
			name:    "no container on a machine without containers",
			machine: withoutContainers,
			args:    []string{"--no-container"},
			expect:  "",
		},
		{
			name:      "unknown container",
			machine:   withContainers,
			args:      []string{"--container", "nope"},
			expectErr: "container named nope is not present in machine 3d8d9d16f14683, try running with --select to see a list",
		},
		{
			name:      "incomplete configuration defaults to the first container",
			machine:   withIncompleteConfig,
			expect:    "app",
			expectOut: "No container specified, using app\n",
		},
		{
			name:    "named container from incomplete configuration",
			machine: withIncompleteConfig,
			args:    []string{"--container", "sidecar"},
			expect:  "sidecar",
		},
		{
			// IncompleteConfig can be partial, so a name it doesn't list is passed
			// through rather than rejected.
			name:    "container missing from incomplete configuration",
			machine: withIncompleteConfig,
			args:    []string{"--container", "worker"},
			expect:  "worker",
		},
		{
			// Nothing is known about the containers, so no container is named and
			// the SSH server picks its default target.
			name:    "missing configuration",
			machine: withoutConfig,
			expect:  "",
		},
		{
			name:      "select with missing configuration",
			machine:   withoutConfig,
			args:      []string{"--select"},
			expect:    "",
			expectOut: "Couldn't read the containers of machine e2865013b10d86, connecting to its default target\n",
		},
		{
			// The name can't be checked, so it's passed through to the SSH server.
			name:    "named container with missing configuration",
			machine: withoutConfig,
			args:    []string{"--container", "app"},
			expect:  "app",
		},
		{
			name:    "no container with missing configuration",
			machine: withoutConfig,
			args:    []string{"--no-container"},
			expect:  "",
		},
		{
			name:      "conflicting container flags with missing configuration",
			machine:   withoutConfig,
			args:      []string{"--no-container", "--container", "app"},
			expectErr: "--container and --no-container are mutually exclusive",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, errOut := sshFlagContext(t, tc.args...)

			container, err := selectContainer(ctx, tc.machine)
			if tc.expectErr != "" {
				require.EqualError(t, err, tc.expectErr)
				code := tracing.WorkflowErrorSSHContainerNotFound
				if len(tc.args) > 0 && tc.args[0] == "--no-container" {
					code = tracing.WorkflowErrorSSHContainerFlags
				}
				require.Equal(t, code, tracing.WorkflowErrorCodeFor(err))

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.expect, container)
			assert.Equal(t, tc.expectOut, errOut.String())
		})
	}
}

// The remote command writes to stdout, so notes about the selected Machine must
// not end up there.
func TestSelectListedMachineNotesGoToStderr(t *testing.T) {
	iad := &fly.Machine{ID: "3d8d9d16f14683", Region: "iad", State: fly.MachineStateStarted}
	ord := &fly.Machine{ID: "9080e6e2f24d83", Region: "ord", State: fly.MachineStateStarted}

	for _, tc := range []struct {
		name         string
		machines     []*fly.Machine
		args         []string
		expectErrOut string
	}{
		{
			name:         "no machine specified",
			machines:     []*fly.Machine{iad, ord},
			expectErrOut: "No machine specified, using 3d8d9d16f14683 in region iad\n",
		},
		{
			name:         "select with one machine",
			machines:     []*fly.Machine{iad},
			args:         []string{"--select"},
			expectErrOut: "Only one machine available, selecting 3d8d9d16f14683 in region iad\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newConsole()
			require.NoError(t, cmd.ParseFlags(tc.args))
			io, _, out, errOut := iostreams.Test()
			ctx := flag.NewContext(iostreams.NewContext(t.Context(), io), cmd.Flags())

			machine, err := selectListedMachine(ctx, &flaps.App{Name: "demo"}, tc.machines, nil)
			require.NoError(t, err)
			assert.Equal(t, iad.ID, machine.ID)
			assert.Empty(t, out.String())
			assert.Equal(t, tc.expectErrOut, errOut.String())
		})
	}
}

// Ensure an explicit SSH destination is distinguishable from the selected Machine without recording it.
func TestConsoleTarget(t *testing.T) {
	for _, args := range [][]string{nil, {"--address", "private.example"}, {"private.example"}} {
		ctx, _ := sshFlagContext(t, args...)
		want := "selected_machine"
		if len(args) > 0 {
			want = "explicit"
		}
		require.Equal(t, want, consoleTarget(ctx))
	}
}

func TestConsoleReusesAppOrganization(t *testing.T) {
	for _, tc := range []struct {
		slug, network, wantEstablish string
	}{
		{"demo", "blue", "establish renamed blue"},
		{"personal", "default", "establish personal "},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			agenttest.Start(t, tc.wantEstablish, "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ios, _, _, _ := iostreams.Test()
			ctx = iostreams.NewContext(ctx, ios)
			ctx = config.NewContext(ctx, &config.Config{Tokens: new(tokens.Tokens)})
			ctx = flag.NewContext(appconfig.WithName(ctx, "example"), newConsole().Flags())
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
					return &flaps.App{Name: name, Network: tc.network, Organization: flaps.AppOrganizationInfo{Slug: tc.slug}}, nil
				},
				ListActiveFunc: func(context.Context, string) ([]*fly.Machine, error) {
					return []*fly.Machine{{ID: "m", State: "started", PrivateIP: "fdaa::1", Config: &fly.MachineConfig{}}}, nil
				},
			})
			lookups := 0
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					lookups++
					require.Equal(t, 1, lookups)
					require.Equal(t, tc.slug, slug)

					return &uiex.Organization{ID: "org-id", Slug: "renamed"}, nil
				},
			})
			// Tunnel setup succeeded. Stop at the first SSH operation.
			reachedSSH := errors.New("reached certificate issuance")
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				IssueSSHCertificateFunc: func(_ context.Context, orgID string, _ []string, _ []string, _ *int, _ ed25519.PublicKey) (*fly.IssuedCertificate, error) {
					require.Equal(t, "org-id", orgID)

					return nil, reachedSSH
				},
			})
			require.ErrorIs(t, runConsole(ctx), reachedSSH)
			require.Equal(t, 1, lookups)
		})
	}
}
