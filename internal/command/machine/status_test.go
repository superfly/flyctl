package machine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestMachineStatusImageDigest(t *testing.T) {
	const digest = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	m := &fly.Machine{ID: "abc", Config: &fly.MachineConfig{}, ImageRef: fly.MachineImageRef{Repository: "gitea/gitea", Tag: "28.5.0", Digest: digest}}
	client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return m, nil }}
	out, err := runCommand(t, newStatus(), runMachineStatus, client, m.ID)
	require.NoError(t, err)
	require.Contains(t, out, digest)
}

func TestMachineStatusCacheDisk(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		json       bool
	}{
		{name: "mounted", path: "/cache"},
		{name: "raw"},
		{name: "json", path: "/cache", json: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &fly.Machine{ID: "abc", Config: &fly.MachineConfig{Guest: &fly.MachineGuest{}, CacheDrive: &fly.MachineCacheDrive{SizeMB: 1024, Path: tc.path}}}
			client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return m, nil }}
			cmd := newStatus()
			args := []string{m.ID}
			if tc.json {
				args = append(args, "--display-config")
			}
			require.NoError(t, cmd.Flags().Parse(args))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = appconfig.WithName(ctx, "test")
			ctx = flapsutil.NewContextWithClient(ctx, client)
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = config.NewContext(ctx, &config.Config{})
			require.NoError(t, runMachineStatus(ctx))
			if tc.json {
				var config map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(out.Bytes(), &config))
				require.Contains(t, config, "cache_disk")
				require.NotContains(t, config, "cache_drive")
				require.JSONEq(t, `{"size_mb":1024,"path":"/cache"}`, string(config["cache_disk"]))
			} else {
				require.Contains(t, out.String(), "Cache Disk Size")
				require.Contains(t, out.String(), "1024 MiB")
				if tc.path == "" {
					require.Contains(t, out.String(), "raw device")
				} else {
					require.Contains(t, out.String(), tc.path)
				}
			}
		})
	}
}

func TestMachineStatusRootfsUsage(t *testing.T) {
	for _, tc := range []struct{ name, state, events, want string }{
		{"unmeasured", "started", `[]`, "unknown (measured at next stop/suspend)"},
		{"stopped", "stopped", `[{"status":"stopped","timestamp":1000,"request":{"rootfs_usage":{"image_bytes":"1048576","overlay_bytes":"1048576"}}}]`, "2.0 MiB"},
		{"suspended zero", "suspended", `[{"status":"suspended","timestamp":1000,"request":{"rootfs_usage":{"image_bytes":"0","overlay_bytes":"0"}}}]`, "0 B"},
		{"newest measurement", "started", `[{"status":"started","timestamp":3000},{"status":"suspended","timestamp":2000,"request":{"rootfs_usage":{"image_bytes":"1048576","overlay_bytes":"1048576"}}},{"status":"stopped","timestamp":1000,"request":{"rootfs_usage":{"image_bytes":"1048576","overlay_bytes":"0"}}}]`, "2.0 MiB (measured "},
		{"other status", "started", `[{"status":"started","timestamp":1000,"request":{"rootfs_usage":{"image_bytes":"1048576","overlay_bytes":"1048576"}}}]`, "2.0 MiB (measured "},
		{"first measurement wins", "started", `[{"timestamp":1000,"request":{"rootfs_usage":{"image_bytes":"1048576","overlay_bytes":"0"}}},{"timestamp":2000,"request":{"rootfs_usage":{"image_bytes":"1048576","overlay_bytes":"1048576"}}}]`, "1.0 MiB (measured "},
		{"no request", "started", `[{"status":"stopped","timestamp":1000}]`, "unknown (measured at next stop/suspend)"},
		{"partial", "started", `[{"status":"stopped","timestamp":1000,"request":{"rootfs_usage":{"image_bytes":"1048576"}}}]`, "unknown (measured at next stop/suspend)"},
		{"overflow", "started", `[{"status":"stopped","timestamp":1000,"request":{"rootfs_usage":{"image_bytes":"18446744073709551615","overlay_bytes":"1"}}}]`, "unknown (measured at next stop/suspend)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &fly.Machine{ID: "abc", State: tc.state, Config: &fly.MachineConfig{Guest: &fly.MachineGuest{}}}
			require.NoError(t, json.Unmarshal([]byte(tc.events), &m.Events))
			client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return m, nil }}
			cmd := newStatus()
			require.NoError(t, cmd.Flags().Parse([]string{m.ID}))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = appconfig.WithName(ctx, "test")
			ctx = flapsutil.NewContextWithClient(ctx, client)
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = config.NewContext(ctx, &config.Config{})
			require.NoError(t, runMachineStatus(ctx))
			require.Contains(t, out.String(), "RootFS Size")
			require.Contains(t, out.String(), tc.want)
			if tc.state == "stopped" || tc.state == "suspended" {
				require.NotContains(t, out.String(), "(measured ")
			}
		})
	}
}

// FLYCTL-12YB: a machine whose host isn't reporting ok has no config, and a
// partial config can have no guest.
func TestMachineStatusWithoutConfig(t *testing.T) {
	for _, tc := range []struct {
		name          string
		machine       *fly.Machine
		displayConfig bool
		warning       string
		want          []string
	}{
		{
			name:    "no config",
			machine: &fly.Machine{ID: "abc", HostStatus: "unreachable"},
			warning: `Machine abc's config isn't available (host status "unreachable")`,
		},
		{
			name:    "no guest",
			machine: &fly.Machine{ID: "abc", Config: &fly.MachineConfig{}},
		},
		{
			name:    "incomplete config",
			machine: &fly.Machine{ID: "abc", HostStatus: "unknown", IncompleteConfig: &fly.MachineConfig{Guest: &fly.MachineGuest{CPUKind: "shared", CPUs: 2}}},
			warning: `Only part of machine abc's config is available (host status "unknown")`,
			want:    []string{"shared"},
		},
		{
			name:          "display config with no config",
			machine:       &fly.Machine{ID: "abc", HostStatus: "unreachable"},
			displayConfig: true,
			warning:       `Machine abc's config isn't available`,
		},
		{
			name: "check without updated_at and nil event",
			machine: &fly.Machine{
				ID: "abc", Config: &fly.MachineConfig{},
				Checks: []*fly.MachineCheckStatus{{Name: "http", Status: "warning"}},
				Events: []*fly.MachineEvent{nil, {Type: "start", Status: "started"}},
			},
			want: []string{"http", "started"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return tc.machine, nil }}
			cmd := newStatus()
			args := []string{tc.machine.ID}
			if tc.displayConfig {
				args = append(args, "--display-config")
			}
			require.NoError(t, cmd.Flags().Parse(args))
			ios, _, out, errOut := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = appconfig.WithName(ctx, "test")
			ctx = flapsutil.NewContextWithClient(ctx, client)
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = config.NewContext(ctx, &config.Config{})
			require.NoError(t, runMachineStatus(ctx))
			if tc.displayConfig {
				require.Equal(t, "null\n", out.String())
			} else {
				require.Contains(t, out.String(), "Machine ID: abc")
			}
			if tc.warning != "" {
				require.Contains(t, errOut.String(), tc.warning)
			} else {
				require.Empty(t, errOut.String())
			}
			for _, w := range tc.want {
				require.Contains(t, out.String(), w)
			}
			if tc.name == "incomplete config" {
				require.Regexp(t, `Memory\s+│\s*\n`, out.String())
			}
		})
	}
}

func TestMachineStatusJSON(t *testing.T) {
	m := &fly.Machine{
		ID: "abc", State: "started", Region: "ord",
		Config: &fly.MachineConfig{Image: "nginx"},
		Checks: []*fly.MachineCheckStatus{{Name: "http", Status: "passing"}},
	}
	client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return m, nil }}
	cmd := newStatus()
	require.NoError(t, cmd.Flags().Parse([]string{m.ID, "--json"}))
	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	ctx = appconfig.WithName(ctx, "test")
	ctx = flapsutil.NewContextWithClient(ctx, client)
	ctx = flag.NewContext(ctx, cmd.Flags())
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	require.NoError(t, runMachineStatus(ctx))

	var got fly.Machine
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.Equal(t, "abc", got.ID)
	require.Equal(t, "started", got.State)
	require.Equal(t, "nginx", got.Config.Image)
	require.Len(t, got.Checks, 1)
}
