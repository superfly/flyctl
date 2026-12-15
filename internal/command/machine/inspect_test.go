package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

type inspectRun struct {
	out, errOut string
	err         error
}

// runInspect parses args with cmd's flags and runs fn against client, for
// app "app", without a terminal. --json in args sets JSON output.
func runInspect(t *testing.T, cmd *cobra.Command, fn func(context.Context) error, client flapsutil.FlapsClient, args ...string) inspectRun {
	t.Helper()
	require.NoError(t, cmd.ParseFlags(args))
	ios, _, out, errOut := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: flag.GetBool(ctx, "json")})
	ctx = appconfig.WithName(ctx, "app")
	ctx = flapsutil.NewContextWithClient(ctx, client)
	err := fn(ctx)

	return inspectRun{out.String(), errOut.String(), err}
}

func machineIn(state string) func(context.Context, string, string) (*fly.Machine, error) {
	return func(_ context.Context, _, id string) (*fly.Machine, error) {
		return &fly.Machine{ID: id, State: state, InstanceID: "01JF3A0B1C2D3E4F5G6H7J8K9M"}, nil
	}
}

func flapsErr(status int, msg string) error {
	return &flaps.FlapsError{OriginalError: errors.New(msg), ResponseStatusCode: status}
}

var testProcesses = fly.MachinePsResponse{
	{Pid: 1, Command: "/fly/init", Cpu: 0, Rss: 5 << 20, Rtime: 400000},
	{Pid: 2, Rtime: 400000},
	{Pid: 600, Command: "node server.js " + strings.Repeat("--flag ", 30), Directory: "/app", Cpu: 12, Rss: 180 << 20, Rtime: 3700,
		ListenSockets: []fly.ListenSocket{{Proto: "tcp", Address: "[::]:8080"}, {Proto: "tcp", Address: "0.0.0.0:9091"}}},
	{Pid: 640, Command: "sidecar", Cpu: 30, Rss: 10 << 20, Rtime: 42},
}

func psClient(calls *int) *mock.FlapsClient {
	return &mock.FlapsClient{
		GetFunc: machineIn(fly.MachineStateStarted),
		GetProcessesFunc: func(_ context.Context, _, _ string) (fly.MachinePsResponse, error) {
			*calls++

			return append(fly.MachinePsResponse{}, testProcesses...), nil
		},
	}
}

func TestPsTable(t *testing.T) {
	var calls int
	r := runInspect(t, newPs(), runPs, psClient(&calls), "m1")
	require.NoError(t, r.err)
	assert.Equal(t, 1, calls)
	assert.Contains(t, r.out, "/fly/init")
	assert.Contains(t, r.out, "[::]:8080, 0.0.0.0:9091")
	assert.Contains(t, r.out, "180 MiB")
	assert.Contains(t, r.out, "4d15h", "rtime is shown in days and hours")
	assert.Contains(t, r.out, "…", "long command lines are shortened")
	assert.NotContains(t, r.out, strings.Repeat("--flag ", 30))
	assert.Equal(t, "1 processes without a command line not shown; pass --all to include them\n", r.errOut)

	lines := strings.Split(strings.TrimSpace(r.out), "\n")
	assert.Len(t, lines, 4, "header and three processes, without the one with no command line")
}

func TestPsAllAndSort(t *testing.T) {
	var calls int
	r := runInspect(t, newPs(), runPs, psClient(&calls), "m1", "--all", "--sort", "cpu", "--order", "desc")
	require.NoError(t, r.err)
	assert.Empty(t, r.errOut)

	var pids []string
	for _, line := range strings.Split(strings.TrimSpace(r.out), "\n")[1:] {
		pids = append(pids, strings.TrimSpace(strings.Split(line, "│")[0]))
	}
	assert.Equal(t, []string{"640", "600", "1", "2"}, pids, "highest CPU first, ties by PID")
}

func TestPsJSONKeepsEveryProcessAndField(t *testing.T) {
	var calls int
	r := runInspect(t, newPs(), runPs, psClient(&calls), "m1", "--json", "--sort", "rss", "--order", "desc")
	require.NoError(t, r.err)

	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(r.out), &got))
	require.Len(t, got, 4)
	assert.EqualValues(t, 600, got[0]["pid"])
	assert.Equal(t, "/app", got[0]["directory"])
	assert.Equal(t, testProcesses[2].Command, got[0]["command"], "--json keeps the whole command line")
	assert.Len(t, got[0]["listen_sockets"], 2)
}

func TestPsEmptyJSONIsAnArray(t *testing.T) {
	client := &mock.FlapsClient{
		GetFunc: machineIn(fly.MachineStateStarted),
		GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
			return nil, nil
		},
	}
	r := runInspect(t, newPs(), runPs, client, "m1", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, "[]\n", r.out)
}

func TestPsNeedsAStartedMachine(t *testing.T) {
	for state, suggestion := range map[string]string{
		fly.MachineStateStopped: "fly machine start m1",
		"archived":              "fly machine status m1",
	} {
		t.Run(state, func(t *testing.T) {
			var calls int
			client := psClient(&calls)
			client.GetFunc = machineIn(state)
			r := runInspect(t, newPs(), runPs, client, "m1")
			require.ErrorContains(t, r.err, "machine m1 is "+state)
			assert.Contains(t, flyerr.GetErrorSuggestion(r.err), suggestion)
			assert.Zero(t, calls, "the processes route isn't called")
		})
	}

	t.Run("stopped after the lookup", func(t *testing.T) {
		client := &mock.FlapsClient{
			GetFunc: machineIn(fly.MachineStateStarted),
			GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
				return nil, flapsErr(http.StatusPreconditionFailed, "machine not running")
			},
		}
		r := runInspect(t, newPs(), runPs, client, "m1")
		require.ErrorContains(t, r.err, "it isn't running")
	})
}

func TestPsAccessError(t *testing.T) {
	client := &mock.FlapsClient{
		GetFunc: machineIn(fly.MachineStateStarted),
		GetProcessesFunc: func(context.Context, string, string) (fly.MachinePsResponse, error) {
			return nil, flapsErr(http.StatusForbidden, "unauthorized")
		},
	}
	r := runInspect(t, newPs(), runPs, client, "m1")
	require.ErrorContains(t, r.err, "your token can't read the processes of Machines in app app")
	assert.Contains(t, flyerr.GetErrorSuggestion(r.err), "fly tokens create readonly")
}

func TestPsRejectsBadSortFlags(t *testing.T) {
	var calls int
	r := runInspect(t, newPs(), runPs, psClient(&calls), "m1", "--sort", "mem")
	require.ErrorContains(t, r.err, `invalid --sort "mem"`)
	r = runInspect(t, newPs(), runPs, psClient(&calls), "m1", "--order", "up")
	require.ErrorContains(t, r.err, `invalid --order "up"`)
	assert.Zero(t, calls)
}

func TestFormatRunTime(t *testing.T) {
	for secs, want := range map[uint64]string{
		42:     "42s",
		725:    "12m5s",
		18720:  "5h12m",
		403200: "4d16h",
	} {
		assert.Equal(t, want, formatRunTime(secs), "%d seconds", secs)
	}
}

// versionsAPI serves the versions list route for ListMachineVersions,
// which builds its request with the client's NewRequest.
func versionsAPI(t *testing.T, status int, body string) func(context.Context, string, string, any, map[string][]string) (*http.Request, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/apps/app/machines/m1/versions", r.URL.Path)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)

	return func(ctx context.Context, method, path string, _ any, _ map[string][]string) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, method, server.URL+"/v1"+path, nil)
	}
}

const testVersions = `[
	{"version":"01JF2Q7X3V9ZK8B5N6M4C2D1E0","user_config":{"image":"nginx:1","guest":{"cpu_kind":"shared","cpus":1,"memory_mb":256}}},
	{"version":"01JF3A0B1C2D3E4F5G6H7J8K9M","user_config":{"image":"nginx:2","guest":{"cpu_kind":"shared","cpus":1,"memory_mb":512}}}
]`

func TestVersionsListNewestFirst(t *testing.T) {
	client := &mock.FlapsClient{GetFunc: machineIn("stopped"), NewRequestFunc: versionsAPI(t, http.StatusOK, testVersions)}

	r := runInspect(t, newVersionsList(), runVersionsList, client, "m1")
	require.NoError(t, r.err)
	lines := strings.Split(strings.TrimSpace(r.out), "\n")
	require.Len(t, lines, 3)
	assert.Contains(t, lines[1], "01JF3A0B1C2D3E4F5G6H7J8K9M")
	assert.Contains(t, lines[1], "yes")
	assert.Contains(t, lines[1], "shared-cpu-1x:512MB")
	assert.Contains(t, lines[2], "nginx:1")

	r = runInspect(t, newVersionsList(), runVersionsList, client, "m1", "--json")
	require.NoError(t, r.err)
	var got []versionEntry
	require.NoError(t, json.Unmarshal([]byte(r.out), &got))
	require.Len(t, got, 2)
	assert.Equal(t, "01JF3A0B1C2D3E4F5G6H7J8K9M", got[0].Version)
	assert.True(t, got[0].Current)
	assert.False(t, got[1].Current)
	require.NotNil(t, got[1].CreatedAt)
	assert.Equal(t, 2024, got[1].CreatedAt.Year(), "created_at comes from the ULID")
	assert.Equal(t, "nginx:1", got[1].UserConfig.Image)
}

func TestVersionsListAccessError(t *testing.T) {
	client := &mock.FlapsClient{GetFunc: machineIn("started"), NewRequestFunc: versionsAPI(t, http.StatusUnauthorized, `{"error":"unauthorized"}`)}
	r := runInspect(t, newVersionsList(), runVersionsList, client, "m1")
	require.ErrorContains(t, r.err, "your token can't read Machine versions in app app")
}

func versionClient(t *testing.T, configs map[string]*fly.MachineConfig, getErr error) (*mock.FlapsClient, *[]string) {
	var asked []string
	client := &mock.FlapsClient{
		GetFunc: machineIn("started"),
		GetMachineVersionFunc: func(_ context.Context, _, _, version string, out any) error {
			asked = append(asked, version)
			if getErr != nil {
				return getErr
			}
			cfg, ok := configs[version]
			if !ok {
				return flaps.ErrFlapsNotFound
			}
			out.(*fly.Machine).Config = cfg

			return nil
		},
		NewRequestFunc: versionsAPI(t, http.StatusOK, testVersions),
	}

	return client, &asked
}

func TestVersionsShow(t *testing.T) {
	client, _ := versionClient(t, map[string]*fly.MachineConfig{
		"01JF2Q7X3V9ZK8B5N6M4C2D1E0": {Image: "nginx:1"},
	}, nil)

	r := runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E0")
	require.NoError(t, r.err)
	assert.Contains(t, r.out, "Version 01JF2Q7X3V9ZK8B5N6M4C2D1E0 of machine m1 (created 2024-")
	assert.Contains(t, r.out, `"image": "nginx:1"`)

	r = runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E0", "--json")
	require.NoError(t, r.err)
	var got versionEntry
	require.NoError(t, json.Unmarshal([]byte(r.out), &got))
	assert.Equal(t, "01JF2Q7X3V9ZK8B5N6M4C2D1E0", got.Version)
	assert.False(t, got.Current)
	assert.Equal(t, "nginx:1", got.UserConfig.Image)
}

func TestVersionsLowercaseIDs(t *testing.T) {
	client, asked := versionClient(t, map[string]*fly.MachineConfig{
		"01JF2Q7X3V9ZK8B5N6M4C2D1E0": {Image: "nginx:1"},
		"01JF3A0B1C2D3E4F5G6H7J8K9M": {Image: "nginx:2"},
	}, nil)

	r := runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "01jf3a0b1c2d3e4f5g6h7j8k9m", "--json")
	require.NoError(t, r.err)
	var got versionEntry
	require.NoError(t, json.Unmarshal([]byte(r.out), &got))
	assert.Equal(t, "01JF3A0B1C2D3E4F5G6H7J8K9M", got.Version)
	assert.True(t, got.Current, "a lowercase ID of the current version is current")

	r = runInspect(t, newVersionsDiff(), runVersionsDiff, client, "m1", "01jf2q7x3v9zk8b5n6m4c2d1e0", "--json")
	require.NoError(t, r.err)
	assert.Contains(t, r.out, `"from": "01JF2Q7X3V9ZK8B5N6M4C2D1E0"`)
	assert.Equal(t, []string{"01JF3A0B1C2D3E4F5G6H7J8K9M", "01JF2Q7X3V9ZK8B5N6M4C2D1E0", "01JF3A0B1C2D3E4F5G6H7J8K9M"}, *asked)
}

func TestVersionsShowMissingVersion(t *testing.T) {
	t.Run("not a ULID", func(t *testing.T) {
		client, asked := versionClient(t, nil, nil)
		r := runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "v2")
		require.ErrorContains(t, r.err, "machine m1 has no version v2: version IDs are 26-character ULIDs")
		assert.Empty(t, *asked)
	})

	t.Run("404", func(t *testing.T) {
		client, _ := versionClient(t, nil, nil)
		r := runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E1")
		require.EqualError(t, r.err, "machine m1 has no version 01JF2Q7X3V9ZK8B5N6M4C2D1E1")
		assert.Contains(t, flyerr.GetErrorSuggestion(r.err), "fly machine versions list m1")
	})

	t.Run("machine gone", func(t *testing.T) {
		client, _ := versionClient(t, nil, flapsErr(http.StatusNotFound, "failed to get VM m1: machine not found"))
		r := runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E0")
		require.ErrorContains(t, r.err, "could not get machine m1: failed to get VM m1: machine not found")
		assert.Contains(t, flyerr.GetErrorSuggestion(r.err), "fly machine list --app app")
	})

	t.Run("server error for a version that isn't listed", func(t *testing.T) {
		client, _ := versionClient(t, nil, flapsErr(http.StatusInternalServerError, "internal server error"))
		r := runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E1")
		require.EqualError(t, r.err, "machine m1 has no version 01JF2Q7X3V9ZK8B5N6M4C2D1E1")
	})

	t.Run("server error for a listed version", func(t *testing.T) {
		client, _ := versionClient(t, nil, flapsErr(http.StatusInternalServerError, "internal server error"))
		r := runInspect(t, newVersionsShow(), runVersionsShow, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E0")
		require.ErrorContains(t, r.err, "could not get version 01JF2Q7X3V9ZK8B5N6M4C2D1E0 of machine m1: internal server error")
	})
}

func TestVersionsDiff(t *testing.T) {
	client, asked := versionClient(t, map[string]*fly.MachineConfig{
		"01JF2Q7X3V9ZK8B5N6M4C2D1E0": {Image: "nginx:1", Env: map[string]string{"A": "1", "GONE": "x"},
			Guest: &fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 256}},
		"01JF3A0B1C2D3E4F5G6H7J8K9M": {Image: "nginx:2", Env: map[string]string{"A": "1", "NEW": "y"},
			Guest: &fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 512}},
	}, nil)

	r := runInspect(t, newVersionsDiff(), runVersionsDiff, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E0")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"01JF2Q7X3V9ZK8B5N6M4C2D1E0", "01JF3A0B1C2D3E4F5G6H7J8K9M"}, *asked, "compares with the current version")
	assert.Equal(t, `Changes from 01JF2Q7X3V9ZK8B5N6M4C2D1E0 to 01JF3A0B1C2D3E4F5G6H7J8K9M on machine m1:
- env.GONE: "x"
+ env.NEW: "y"
~ guest.memory_mb: 256 -> 512
~ image: "nginx:1" -> "nginx:2"
`, r.out)

	r = runInspect(t, newVersionsDiff(), runVersionsDiff, client, "m1", "01JF2Q7X3V9ZK8B5N6M4C2D1E0", "01JF2Q7X3V9ZK8B5N6M4C2D1E0", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"machine_id":"m1","from":"01JF2Q7X3V9ZK8B5N6M4C2D1E0","to":"01JF2Q7X3V9ZK8B5N6M4C2D1E0","changes":[]}`, r.out)
}

func TestDiffConfigs(t *testing.T) {
	changes, err := diffConfigs(
		&fly.MachineConfig{Services: []fly.MachineService{{InternalPort: 8080}}, Metadata: map[string]string{}},
		&fly.MachineConfig{Services: []fly.MachineService{{InternalPort: 9090}, {InternalPort: 22}}},
	)
	require.NoError(t, err)

	var got []string
	for _, c := range changes {
		got = append(got, c.Path+" "+string(c.From)+" "+string(c.To))
	}
	assert.Equal(t, []string{
		"services[0].internal_port 8080 9090",
		"services[1].internal_port  22",
	}, got)

	changes, err = diffConfigs(
		&fly.MachineConfig{Metadata: map[string]string{"com.example.team": "a"}},
		&fly.MachineConfig{Metadata: map[string]string{"com.example.team": "b", "plain": "c"}},
	)
	require.NoError(t, err)
	require.Len(t, changes, 2)
	assert.Equal(t, "metadata.plain", changes[0].Path)
	assert.Equal(t, `metadata["com.example.team"]`, changes[1].Path, "keys with dots are quoted")

	changes, err = diffConfigs(nil, &fly.MachineConfig{Image: "x"})
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Nil(t, changes[0].From)
}

func TestParseMetadataArgs(t *testing.T) {
	id, pairs, err := parseMetadataArgs([]string{"m1", "a=1", "b=x=y", "a=2"})
	require.NoError(t, err)
	assert.Equal(t, "m1", id)
	assert.Equal(t, []metadataPair{{"a", "2"}, {"b", "x=y"}}, pairs, "a later value wins and values may hold =")

	id, pairs, err = parseMetadataArgs([]string{"a=1"})
	require.NoError(t, err)
	assert.Empty(t, id)
	assert.Len(t, pairs, 1)

	for args, want := range map[string]string{
		"m1":        "no KEY=VALUE pairs",
		"m1 a=1 b":  `"b" isn't a KEY=VALUE pair`,
		"m1 =1":     "has no key",
		"m1 a=":     "has an empty value",
		"m1 a=  ":   "has an empty value",
		"a=1 m1 b=": `"m1" isn't a KEY=VALUE pair`,
	} {
		_, _, err := parseMetadataArgs(strings.Fields(args))
		require.ErrorContains(t, err, want, args)
	}
}

func TestIsPlatformMetadataKey(t *testing.T) {
	for _, k := range []string{
		fly.MachineConfigMetadataKeyFlyProcessGroup, fly.MachineConfigMetadataKeyFlyPlatformVersion,
		fly.MachineConfigMetadataKeyFlyReleaseId, fly.MachineConfigMetadataKeyFlyReleaseVersion,
		fly.MachineConfigMetadataKeyFlyctlVersion, fly.MachineConfigMetadataKeyFlyctlBGTag,
		fly.MachineConfigMetadataKeyFlyPreviousAlloc, fly.MachineConfigMetadataKeyFlyManagedPostgres,
		"fly_builder_id", "FLY_custom",
	} {
		assert.True(t, isPlatformMetadataKey(k), k)
	}
	for _, k := range []string{"team", "flyer", "role", "my_fly_key"} {
		assert.False(t, isPlatformMetadataKey(k), k)
	}
}

type metadataCalls struct {
	set     []string
	deleted []string
}

func metadataClient(initial map[string]string, calls *metadataCalls) *mock.FlapsClient {
	return &mock.FlapsClient{
		GetFunc: machineIn(fly.MachineStateStopped),
		GetMetadataFunc: func(context.Context, string, string) (map[string]string, error) {
			out := map[string]string{}
			for k, v := range initial {
				out[k] = v
			}

			return out, nil
		},
		SetMetadataFunc: func(_ context.Context, _, _, key, value string) error {
			if key == "fails" {
				return flapsErr(http.StatusForbidden, "unauthorized")
			}
			calls.set = append(calls.set, key+"="+value)

			return nil
		},
		DeleteMetadataFunc: func(_ context.Context, _, _, key string) error {
			calls.deleted = append(calls.deleted, key)

			return nil
		},
	}
}

func TestMetadataList(t *testing.T) {
	var calls metadataCalls
	client := metadataClient(map[string]string{"team": "a", "fly_process_group": "app"}, &calls)

	r := runInspect(t, newMetadataList(), runMetadataList, client, "m1")
	require.NoError(t, r.err)
	lines := strings.Split(strings.TrimSpace(r.out), "\n")
	require.Len(t, lines, 3)
	assert.Contains(t, lines[1], "fly_process_group", "sorted by key")

	r = runInspect(t, newMetadataList(), runMetadataList, client, "m1", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"team":"a","fly_process_group":"app"}`, r.out)

	r = runInspect(t, newMetadataList(), runMetadataList, metadataClient(nil, &calls), "m1", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, "{}\n", r.out)
}

func TestMetadataSet(t *testing.T) {
	var calls metadataCalls
	client := metadataClient(map[string]string{"team": "a"}, &calls)

	r := runInspect(t, newMetadataSet(), runMetadataSet, client, "m1", "team=a", "tier=gold", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"tier=gold"}, calls.set, "a key that already has the value is skipped")
	assert.JSONEq(t, `{"machine_id":"m1","set":["tier"],"skipped":["team"],"metadata":{"team":"a","tier":"gold"}}`, r.out)

	calls = metadataCalls{}
	r = runInspect(t, newMetadataSet(), runMetadataSet, client, "m1", "team=b")
	require.NoError(t, r.err)
	assert.Equal(t, "Set team on machine m1\n", r.out)
	assert.Equal(t, []string{"team=b"}, calls.set)
}

func TestMetadataSetNeedsAMachineIDWithoutATerminal(t *testing.T) {
	var calls metadataCalls
	r := runInspect(t, newMetadataSet(), runMetadataSet, metadataClient(nil, &calls), "team=a")
	require.ErrorContains(t, r.err, "a machine ID must be specified when not running interactively")
	assert.Empty(t, calls.set)
}

func TestMetadataSetNamesTheMachineIDOnALookupFailure(t *testing.T) {
	var calls metadataCalls
	client := metadataClient(nil, &calls)
	client.GetFunc = func(context.Context, string, string) (*fly.Machine, error) {
		return nil, flaps.ErrFlapsNotFound
	}

	r := runInspect(t, newMetadataSet(), runMetadataSet, client, "team", "gold=1")
	require.ErrorContains(t, r.err, `could not get machine team`)
	require.ErrorContains(t, r.err, `the first argument, "team", is read as a machine ID; pass metadata as KEY=VALUE`)
	assert.Contains(t, flyerr.GetErrorSuggestion(r.err), "fly machine list --app app", "the lookup suggestion is kept")
	assert.Empty(t, calls.set)
}

func TestMetadataPlatformKeysNeedYes(t *testing.T) {
	var calls metadataCalls
	client := metadataClient(map[string]string{"fly_process_group": "app", "team": "a"}, &calls)

	r := runInspect(t, newMetadataSet(), runMetadataSet, client, "m1", "tier=gold", "fly_process_group=worker")
	require.Error(t, r.err)
	assert.True(t, prompt.IsNonInteractive(r.err))
	assert.Contains(t, r.err.Error(), "fly_process_group is managed by Fly.io: pass --yes to set it")
	assert.Empty(t, calls.set, "nothing changes when one key needs confirming")

	r = runInspect(t, newMetadataUnset(), runMetadataUnset, client, "m1", "team", "fly_process_group")
	require.ErrorContains(t, r.err, "pass --yes to remove it")

	r = runInspect(t, newMetadataSet(), runMetadataSet, client, "m1", "fly_process_group=worker", "fly_release_id=r2")
	require.ErrorContains(t, r.err, "fly_process_group, fly_release_id are managed by Fly.io: pass --yes to set them")
	assert.Empty(t, calls.deleted)

	r = runInspect(t, newMetadataSet(), runMetadataSet, client, "m1", "fly_process_group=app")
	require.NoError(t, r.err, "a key that keeps its value needs no confirmation")

	r = runInspect(t, newMetadataSet(), runMetadataSet, client, "m1", "fly_process_group=worker", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"fly_process_group=worker"}, calls.set)

	r = runInspect(t, newMetadataUnset(), runMetadataUnset, client, "m1", "fly_process_group", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"fly_process_group"}, calls.deleted)
}

func TestMetadataPlatformKeysAskInATerminal(t *testing.T) {
	for _, answer := range []bool{true, false} {
		t.Run(fmt.Sprintf("answer %v", answer), func(t *testing.T) {
			var questions []string
			orig := confirmPlatformKeysPrompt
			t.Cleanup(func() { confirmPlatformKeysPrompt = orig })
			confirmPlatformKeysPrompt = func(_ context.Context, q string) (bool, error) {
				questions = append(questions, q)

				return answer, nil
			}

			var calls metadataCalls
			client := metadataClient(map[string]string{"fly_process_group": "app", "team": "a"}, &calls)

			setRun := runInspect(t, newMetadataSet(), runMetadataSet, client, "m1", "tier=gold", "fly_process_group=worker")
			unsetRun := runInspect(t, newMetadataUnset(), runMetadataUnset, client, "m1", "team", "fly_process_group")

			require.Len(t, questions, 2)
			assert.Contains(t, questions[0], "Set fly_process_group on machine m1?")
			assert.Contains(t, questions[1], "Remove fly_process_group on machine m1?")
			if answer {
				require.NoError(t, setRun.err)
				require.NoError(t, unsetRun.err)
				assert.Equal(t, []string{"tier=gold", "fly_process_group=worker"}, calls.set)
				assert.Equal(t, []string{"team", "fly_process_group"}, calls.deleted)
			} else {
				require.EqualError(t, setRun.err, "cancelled: no metadata changed")
				require.EqualError(t, unsetRun.err, "cancelled: no metadata changed")
				assert.True(t, flyerr.IsExpected(setRun.err))
				assert.Empty(t, calls.set, "a no changes no key, not even the ordinary ones")
				assert.Empty(t, calls.deleted)
			}
		})
	}
}

func TestMetadataUnset(t *testing.T) {
	var calls metadataCalls
	client := metadataClient(map[string]string{"team": "a", "tier": "gold"}, &calls)

	r := runInspect(t, newMetadataUnset(), runMetadataUnset, client, "m1", "tier", "missing", "tier", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"tier"}, calls.deleted)
	assert.JSONEq(t, `{"machine_id":"m1","removed":["tier"],"skipped":["missing"],"metadata":{"team":"a"}}`, r.out)

	r = runInspect(t, newMetadataUnset(), runMetadataUnset, client, "m1", "missing")
	require.NoError(t, r.err)
	assert.Equal(t, "missing isn't set on machine m1\n", r.out)

	r = runInspect(t, newMetadataUnset(), runMetadataUnset, client, "m1", "team=a")
	require.ErrorContains(t, r.err, "pass only the key")
}

func TestMetadataSetReportsKeysSetBeforeAFailure(t *testing.T) {
	var calls metadataCalls
	r := runInspect(t, newMetadataSet(), runMetadataSet, metadataClient(nil, &calls), "m1", "a=1", "fails=2", "c=3")
	require.ErrorContains(t, r.err, "your token can't change Machine metadata in app app")
	require.ErrorContains(t, r.err, "(already set: a)")
	assert.Contains(t, flyerr.GetErrorSuggestion(r.err), "fly tokens create deploy")
	assert.Equal(t, []string{"a=1"}, calls.set)
}
