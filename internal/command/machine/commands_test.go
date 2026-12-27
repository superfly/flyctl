package machine

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

const testApp = "test-app"

// leaseFake is a flaps client for commands that lease the machines they
// act on. It records which leases were taken and released.
type leaseFake struct {
	mock.FlapsClient
	mu                 sync.Mutex
	acquired, released []string
}

func newLeaseFake(t *testing.T) *leaseFake {
	f := &leaseFake{}
	f.GetFunc = func(_ context.Context, app, id string) (*fly.Machine, error) {
		assert.Equal(t, testApp, app)
		if id == "missing" {
			return nil, &flaps.FlapsError{OriginalError: errors.New("machine not found"), ResponseStatusCode: 404}
		}

		return &fly.Machine{ID: id, State: "started", HostStatus: fly.HostStatusOk, Version: "v1"}, nil
	}
	f.AcquireLeaseFunc = func(_ context.Context, app, id string, _ *int) (*fly.MachineLease, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.acquired = append(f.acquired, id)

		return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: id + "-lease", Version: "v1"}}, nil
	}
	f.ReleaseLeaseFunc = func(_ context.Context, app, id, nonce string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		assert.Equal(t, id+"-lease", nonce)
		f.released = append(f.released, id)

		return nil
	}

	return f
}

// runCommand runs run with cmd's flags parsed from args, the app set to
// testApp and client as the flaps client. It returns stdout.
func runCommand(t *testing.T, cmd *cobra.Command, run func(context.Context) error, client flapsutil.FlapsClient, args ...string) (string, error) {
	t.Helper()
	require.NoError(t, cmd.ParseFlags(args))
	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: flag.GetBool(ctx, "json")})
	ctx = appconfig.WithName(ctx, testApp)
	ctx = flapsutil.NewContextWithClient(ctx, client)
	err := run(ctx)

	return out.String(), err
}

func TestMachineMissingAfterSelection(t *testing.T) {
	for _, tc := range []struct {
		cmd *cobra.Command
		run func(context.Context) error
	}{
		{newStop(), runMachineStop},
		{newStart(), runMachineStart},
		{newSuspend(), runMachineSuspend},
		{newKill(), runMachineKill},
		{newDestroy(), runMachineDestroy},
	} {
		t.Run(tc.cmd.Name(), func(t *testing.T) {
			client := newLeaseFake(t)
			refusal := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("machine not found")}
			attempts := 0
			fail := func() error {
				attempts++
				return refusal
			}
			client.StopFunc = func(context.Context, string, fly.StopMachineInput, string) error { return fail() }
			client.StartFunc = func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
				refusal.OriginalError = errors.New("no record for machine one")
				return nil, fail()
			}
			client.SuspendFunc = func(context.Context, string, string, string) error { return fail() }
			client.KillFunc = func(context.Context, string, string) error { return fail() }
			client.GetAppFunc = func(context.Context, string) (*flaps.App, error) {
				return &flaps.App{Name: testApp}, nil
			}
			client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error { return fail() }

			args := []string{"one"}
			if tc.cmd.Name() == "destroy" {
				args = append(args, "--force")
			}
			_, err := runCommand(t, tc.cmd, func(ctx context.Context) error {
				return tc.run(appconfig.WithNameSource(ctx, testApp, "FLY_APP"))
			}, client, args...)
			require.Equal(t, 1, attempts)
			var apiErr *flaps.FlapsError
			require.ErrorAs(t, err, &apiErr)
			require.Same(t, refusal, apiErr)
			require.Equal(t, tracing.WorkflowErrorMachineNotFound, tracing.WorkflowErrorCodeFor(err))
			require.ErrorContains(t, err, "one")
			hint := flyerr.GetErrorSuggestion(err)
			require.Contains(t, hint, `Selected app "test-app" from FLY_APP`)
			require.Contains(t, hint, "fly machine list --app test-app")
			require.Contains(t, hint, "--app APP_NAME")
			require.ElementsMatch(t, client.acquired, client.released)
		})
	}
}

func TestRunMachineStop(t *testing.T) {
	f := newLeaseFake(t)
	var stops []fly.StopMachineInput
	var waited []string
	f.StopFunc = func(_ context.Context, app string, in fly.StopMachineInput, nonce string) error {
		require.Equal(t, in.ID+"-lease", nonce, "stop must use the lease it holds")
		stops = append(stops, in)

		return nil
	}
	f.WaitFunc = func(_ context.Context, app, id string, _ ...flaps.WaitOption) error {
		waited = append(waited, id)

		return nil
	}

	out, err := runCommand(t, newStop(), runMachineStop, f, "--signal", "sigterm", "--timeout", "7", "--wait-timeout", "5s", "one", "two")
	require.NoError(t, err)
	require.Equal(t, []fly.StopMachineInput{
		{ID: "one", Signal: "SIGTERM", Timeout: fly.Duration{Duration: 7 * time.Second}},
		{ID: "two", Signal: "SIGTERM", Timeout: fly.Duration{Duration: 7 * time.Second}},
	}, stops)
	require.Equal(t, []string{"one", "two"}, waited)
	require.Contains(t, out, "two has been successfully stopped")
	require.ElementsMatch(t, []string{"one", "two"}, f.released)
}

func TestRunMachineStopDefaultsAndErrors(t *testing.T) {
	t.Run("no signal or timeout and no wait", func(t *testing.T) {
		f := newLeaseFake(t)
		f.StopFunc = func(_ context.Context, _ string, in fly.StopMachineInput, _ string) error {
			require.Equal(t, fly.StopMachineInput{ID: "one"}, in, "the machine's own kill_signal and kill_timeout apply")
			return nil
		}
		_, err := runCommand(t, newStop(), runMachineStop, f, "one")
		require.NoError(t, err)
	})

	t.Run("stop failure stops the loop and releases leases", func(t *testing.T) {
		f := newLeaseFake(t)
		var stops []string
		f.StopFunc = func(_ context.Context, _ string, in fly.StopMachineInput, _ string) error {
			stops = append(stops, in.ID)
			return errors.New("boom")
		}
		_, err := runCommand(t, newStop(), runMachineStop, f, "one", "two")
		require.EqualError(t, err, "could not stop machine one: boom")
		require.Equal(t, []string{"one"}, stops)
		require.ElementsMatch(t, []string{"one", "two"}, f.released)
	})

	t.Run("unknown machine names the app", func(t *testing.T) {
		_, err := runCommand(t, newStop(), runMachineStop, newLeaseFake(t), "missing")
		require.ErrorIs(t, err, flaps.ErrFlapsNotFound)
		require.ErrorContains(t, err, "could not get machine missing")
		require.Contains(t, flyerr.GetErrorSuggestion(err), "fly machine list --app test-app")
	})

	t.Run("wait timeout", func(t *testing.T) {
		f := newLeaseFake(t)
		f.StopFunc = func(context.Context, string, fly.StopMachineInput, string) error { return nil }
		f.WaitFunc = func(context.Context, string, string, ...flaps.WaitOption) error { return context.DeadlineExceeded }
		_, err := runCommand(t, newStop(), runMachineStop, f, "--wait-timeout", "1s", "one")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "machine one did not stop within the wait timeout")
	})
}

func TestRunMachineSuspend(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no wait", []string{"one"}, "one is being suspended"},
		{"wait", []string{"--wait-timeout", "5s", "one"}, "one has been suspended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLeaseFake(t)
			var suspended []string
			waits := 0
			f.SuspendFunc = func(_ context.Context, _ string, id, nonce string) error {
				require.Equal(t, id+"-lease", nonce)
				suspended = append(suspended, id)
				return nil
			}
			f.WaitFunc = func(context.Context, string, string, ...flaps.WaitOption) error {
				waits++
				return nil
			}
			out, err := runCommand(t, newSuspend(), runMachineSuspend, f, tc.args...)
			require.NoError(t, err)
			require.Equal(t, []string{"one"}, suspended)
			require.Equal(t, len(tc.args) > 1, waits == 1)
			require.Contains(t, out, tc.want)
		})
	}

	f := newLeaseFake(t)
	f.SuspendFunc = func(context.Context, string, string, string) error { return errors.New("not suspendable") }
	_, err := runCommand(t, newSuspend(), runMachineSuspend, f, "one")
	require.EqualError(t, err, "could not suspend Machine one: not suspendable")
}

func TestRunMachineRestart(t *testing.T) {
	f := newLeaseFake(t)
	var restarts []fly.RestartMachineInput
	f.RestartFunc = func(_ context.Context, _ string, in fly.RestartMachineInput, nonce string) error {
		require.Equal(t, in.ID+"-lease", nonce)
		restarts = append(restarts, in)
		return nil
	}
	f.WaitFunc = func(context.Context, string, string, ...flaps.WaitOption) error { return nil }

	out, err := runCommand(t, newRestart(), runMachineRestart, f, "--signal", "sigusr1", "--time", "3", "--force", "--skip-health-checks", "one")
	require.NoError(t, err)
	require.Equal(t, []fly.RestartMachineInput{{
		ID: "one", Signal: "SIGUSR1", Timeout: 3 * time.Second, ForceStop: true, SkipHealthChecks: true,
	}}, restarts)
	require.Contains(t, out, "restarted successfully")

	f = newLeaseFake(t)
	f.RestartFunc = func(context.Context, string, fly.RestartMachineInput, string) error { return errors.New("nope") }
	_, err = runCommand(t, newRestart(), runMachineRestart, f, "one")
	require.ErrorContains(t, err, "failed to restart machine one")
	require.ErrorContains(t, err, "nope")
	require.Equal(t, []string{"one"}, f.released)
}

func TestRunMachineKill(t *testing.T) {
	var killed []string
	client := &mock.FlapsClient{
		GetFunc: func(_ context.Context, _ string, id string) (*fly.Machine, error) {
			state := "started"
			if id == "gone" {
				state = "destroyed"
			}
			return &fly.Machine{ID: id, State: state}, nil
		},
		KillFunc: func(_ context.Context, app, id string) error {
			require.Equal(t, testApp, app)
			killed = append(killed, id)
			if id == "fails" {
				return errors.New("host unreachable")
			}

			return nil
		},
	}

	out, err := runCommand(t, newKill(), runMachineKill, client, "one")
	require.NoError(t, err)
	require.Contains(t, out, "machine one was found and is currently in a started state")
	require.Contains(t, out, "kill signal has been sent")

	_, err = runCommand(t, newKill(), runMachineKill, client, "gone")
	require.EqualError(t, err, "machine gone has already been destroyed")

	_, err = runCommand(t, newKill(), runMachineKill, client, "fails")
	require.EqualError(t, err, "could not kill machine fails: host unreachable")
	require.Equal(t, []string{"one", "fails"}, killed)
}

func TestRunMachineCordonAndUncordon(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  func() *cobra.Command
		run  func(context.Context) error
		want string
	}{
		{"cordon", newMachineCordon, runMachineCordon, "Activating cordon on machine"},
		{"uncordon", newMachineUncordon, runMachineUncordon, "Deactivating cordon on machine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLeaseFake(t)
			var calls []string
			record := func(_ context.Context, app, id, nonce string) error {
				require.Equal(t, testApp, app)
				require.Equal(t, id+"-lease", nonce)
				calls = append(calls, id)
				if id == "bad" {
					return errors.New("cordon failed")
				}

				return nil
			}
			f.CordonFunc = record
			f.UncordonFunc = record

			out, err := runCommand(t, tc.cmd(), tc.run, f, "one", "two")
			require.NoError(t, err)
			require.Equal(t, []string{"one", "two"}, calls)
			require.Contains(t, out, tc.want+" one")
			require.ElementsMatch(t, []string{"one", "two"}, f.released)

			calls = nil
			_, err = runCommand(t, tc.cmd(), tc.run, f, "bad", "two")
			require.EqualError(t, err, "cordon failed")
			require.Equal(t, []string{"bad"}, calls, "a failure stops before the next machine")
		})
	}
}

func TestRunLeaseView(t *testing.T) {
	client := &mock.FlapsClient{
		GetFunc: func(_ context.Context, _ string, id string) (*fly.Machine, error) { return &fly.Machine{ID: id}, nil },
		FindLeaseFunc: func(_ context.Context, _ string, id string) (*fly.MachineLease, error) {
			switch id {
			case "free":
				return nil, errors.New("failed to get lease on VM free: lease not found")
			case "broken":
				return nil, errors.New("connection refused")
			}

			return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "n-" + id, Owner: "me@example.com", ExpiresAt: 0}}, nil
		},
	}

	out, err := runCommand(t, newLeaseView(), runLeaseView, client, "held", "free")
	require.NoError(t, err)
	require.Contains(t, out, "n-held")
	require.Contains(t, out, "me@example.com")
	require.NotContains(t, out, "free")

	out, err = runCommand(t, newLeaseView(), runLeaseView, client, "free")
	require.NoError(t, err)
	require.Equal(t, "No leases found\n", out)

	out, err = runCommand(t, newLeaseView(), runLeaseView, client, "--json", "held")
	require.NoError(t, err)
	var leases map[string]fly.MachineLease
	require.NoError(t, json.Unmarshal([]byte(out), &leases))
	require.Equal(t, "n-held", leases["held"].Data.Nonce)

	_, err = runCommand(t, newLeaseView(), runLeaseView, client, "broken")
	require.EqualError(t, err, "connection refused")
}

func TestRunLeaseClear(t *testing.T) {
	var released []string
	client := &mock.FlapsClient{
		FindLeaseFunc: func(_ context.Context, _ string, id string) (*fly.MachineLease, error) {
			if id == "free" {
				return nil, errors.New("failed to get lease on VM free: lease not found")
			}
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "n-" + id}}, nil
		},
		ReleaseLeaseFunc: func(_ context.Context, app, id, nonce string) error {
			require.Equal(t, testApp, app)
			require.Equal(t, "n-"+id, nonce, "clear releases the lease it found")
			released = append(released, id)
			return nil
		},
	}

	out, err := runCommand(t, newLeaseClear(), runLeaseClear, client, "one", "free", "two")
	require.NoError(t, err)
	require.Equal(t, []string{"one", "two"}, released)
	require.Equal(t, "clearing lease for machine one\nclearing lease for machine two\nLease(s) cleared\n", out)

	client.ReleaseLeaseFunc = func(context.Context, string, string, string) error { return errors.New("release failed") }
	_, err = runCommand(t, newLeaseClear(), runLeaseClear, client, "one")
	require.EqualError(t, err, "release failed")
}

func TestMachineListPinnedImageJSON(t *testing.T) {
	const image = "docker.io/gitea/gitea:28.5.0"
	const index = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const child = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const pin = image + "@" + index
	for _, tc := range []struct {
		name, configured, recorded, selected, wantTag string
	}{
		{"edited tag", image, pin, index, ""},
		{"platform child", image, pin, child, ""},
		{"inline pin", pin, pin, child, ""},
		{"machine run or clone", pin, "", child, "28.5.0"},
		{"ordinary tag", image, "", child, "28.5.0"},
		{"different image", image, "other:tag@" + index, child, "28.5.0"},
		{"missing digest", image, pin, "", "28.5.0"},
		{"invalid marker", image, image + "@invalid", child, "28.5.0"},
	} {
		for _, incomplete := range []bool{false, true} {
			name := tc.name
			if incomplete {
				name += "/incomplete"
			}
			t.Run(name, func(t *testing.T) {
				m := &fly.Machine{ID: "m1", ImageRef: fly.MachineImageRef{Repository: "gitea/gitea", Tag: "28.5.0", Digest: tc.selected},
					Config: &fly.MachineConfig{Image: tc.configured, Metadata: map[string]string{"fly_explicit_image_pin": tc.recorded}}}
				if incomplete {
					m.HostStatus = fly.HostStatusUnreachable
					m.IncompleteConfig, m.Config = m.Config, nil
				}
				client := &mock.FlapsClient{ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { return []*fly.Machine{m}, nil }}
				out, err := runCommand(t, newList(), runMachineList, client, "--json")
				require.NoError(t, err)
				var got []fly.Machine
				require.NoError(t, json.Unmarshal([]byte(out), &got))
				require.Len(t, got, 1)
				require.Equal(t, tc.wantTag, got[0].ImageRef.Tag)
				require.Equal(t, tc.selected, got[0].ImageRef.Digest)
				if incomplete {
					require.Nil(t, got[0].Config)
				}
				require.Equal(t, tc.configured, got[0].GetConfig().Image)
				require.Equal(t, "28.5.0", m.ImageRef.Tag)
			})
		}
	}
}

func TestRunMachineList(t *testing.T) {
	const digest = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	machines := []*fly.Machine{
		{
			ID: "m1", Name: "web", State: "started", Region: "ord", HostStatus: fly.HostStatusOk, PrivateIP: "fdaa::1",
			ImageRef: fly.MachineImageRef{Repository: "gitea/gitea", Tag: "28.5.0", Digest: digest},
			Config: &fly.MachineConfig{
				Guest:    &fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 256},
				Mounts:   []fly.MachineMount{{Volume: "vol_data"}},
				Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"},
			},
			Checks: []*fly.MachineCheckStatus{{Name: "http", Status: fly.Passing}, {Name: "role", Status: fly.Critical, Output: "replica"}},
		},
		{ID: "m2", Name: "lost", State: "started", Region: "iad", HostStatus: fly.HostStatusUnreachable, PrivateIP: "fdaa::2", ImageRef: fly.MachineImageRef{Digest: "sha256:unreachable"}},
	}
	client := &mock.FlapsClient{ListFunc: func(_ context.Context, app, state string) ([]*fly.Machine, error) {
		require.Equal(t, testApp, app)
		require.Empty(t, state)
		return machines, nil
	}}

	out, err := runCommand(t, newList(), runMachineList, client)
	require.NoError(t, err)
	require.Contains(t, out, "2 machines have been retrieved from app test-app")
	require.Contains(t, out, "gitea/gitea:28.5.0")
	require.Contains(t, out, "f107dbfaa732")
	require.NotContains(t, out, "unreachable")
	require.Contains(t, out, "1/2", "checks summary counts passing checks")
	require.Contains(t, out, "vol_data")
	require.Contains(t, out, "shared-cpu-1x:256MB")
	require.Contains(t, out, "m2*")
	require.NotContains(t, out, "fdaa::2", "unreachable machines hide stale details")
	require.Contains(t, out, "* These Machines' hosts could not be reached.")

	out, err = runCommand(t, newList(), runMachineList, client, "--quiet")
	require.NoError(t, err)
	require.NotContains(t, out, "retrieved")
	require.Contains(t, out, "m1")
	require.NotContains(t, out, "web")

	out, err = runCommand(t, newList(), runMachineList, client, "--json")
	require.NoError(t, err)
	var got []fly.Machine
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got, 2)
	require.Equal(t, "m1", got[0].ID)
	require.Equal(t, machines[0].ImageRef, got[0].ImageRef)

	client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) { return nil, nil }
	out, err = runCommand(t, newList(), runMachineList, client)
	require.NoError(t, err)
	require.Equal(t, "No machines are available on this app test-app\n", out)
	out, err = runCommand(t, newList(), runMachineList, client, "--quiet")
	require.NoError(t, err)
	require.Empty(t, out)

	client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) { return nil, errors.New("flaps down") }
	_, err = runCommand(t, newList(), runMachineList, client)
	require.EqualError(t, err, "flaps down")
	require.Empty(t, flyerr.GetErrorSuggestion(err))

	// A failed Machine lookup already suggested listing this app's Machines.
	// If that list is also unavailable, direct the user to their apps.
	client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) {
		return nil, flaps.ErrFlapsNotFound
	}
	out, err = runCommand(t, newList(), runMachineList, client, "--json")
	require.Empty(t, out)
	require.ErrorIs(t, err, flaps.ErrFlapsNotFound)
	hint := flyerr.GetErrorSuggestion(err)
	require.Contains(t, hint, testApp)
	require.Contains(t, hint, "fly apps list")
	require.Contains(t, hint, "--app APP_NAME")
	require.NotContains(t, hint, "fly machine list")
}

func TestRunEgressIPs(t *testing.T) {
	apiClient := &mock.Client{
		GetEgressIPAddressesFunc: func(_ context.Context, app string) (map[string][]fly.EgressIPAddress, error) {
			require.Equal(t, testApp, app)
			return map[string][]fly.EgressIPAddress{"m1": {{IP: "1.2.3.4", Version: 4, Region: "ord"}}}, nil
		},
		ReleaseEgressIPAddressFunc: func(context.Context, string, string) (net.IP, net.IP, error) {
			t.Fatal("release must not be called without --yes when not running interactively")
			return nil, nil, nil
		},
	}
	run := func(cmd *cobra.Command, run func(context.Context) error, args ...string) (string, error) {
		require.NoError(t, cmd.ParseFlags(args))
		ios, _, out, _ := iostreams.Test()
		ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
		ctx = appconfig.WithName(ctx, testApp)
		ctx = flyutil.NewContextWithClient(ctx, apiClient)
		err := run(ctx)

		return out.String(), err
	}

	out, err := run(newListEgressIps(), runListEgressIps)
	require.NoError(t, err)
	require.Contains(t, out, "1.2.3.4")
	require.Contains(t, out, "v4")

	_, err = run(newReleaseEgressIP(), runReleaseEgressIP, "m1")
	require.ErrorContains(t, err, "--yes flag must be specified")

	_, err = run(newAllocateEgressIp(), runAllocateEgressIP, "m1")
	require.ErrorContains(t, err, "--yes flag must be specified")

	apiClient.GetEgressIPAddressesFunc = func(context.Context, string) (map[string][]fly.EgressIPAddress, error) {
		return nil, errors.New("graphql down")
	}
	_, err = run(newListEgressIps(), runListEgressIps)
	require.EqualError(t, err, "graphql down")
}

func TestCloneMissingMachinePreservesAppSource(t *testing.T) {
	cmd := newClone()
	require.NoError(t, cmd.ParseFlags([]string{"missing", "--app", testApp}))
	ios, _, _, _ := iostreams.Test()
	ctx := flag.NewContext(iostreams.NewContext(t.Context(), ios), cmd.Flags())
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "config-app"})
	ctx, err := command.RequireAppName(ctx)
	require.NoError(t, err)
	ctx = flapsutil.NewContextWithClient(ctx, newLeaseFake(t))

	err = runMachineClone(ctx)
	require.ErrorIs(t, err, flaps.ErrFlapsNotFound)
	require.Contains(t, flyerr.GetErrorSuggestion(err), `Selected app "test-app" from --app`)
}

func TestMachineStatusWithoutSelectedApp(t *testing.T) {
	for _, machine := range []*fly.GqlMachine{nil, {}, {App: &fly.AppCompact{}}} {
		cmd := newStatus()
		require.NoError(t, cmd.ParseFlags([]string{"missing"}))
		ios, _, _, _ := iostreams.Test()
		ctx := flag.NewContext(iostreams.NewContext(t.Context(), ios), cmd.Flags())
		ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GetMachineFunc: func(_ context.Context, id string) (*fly.GqlMachine, error) {
			require.Equal(t, "missing", id)
			return machine, nil
		}})
		err := runMachineStatus(ctx)
		require.ErrorContains(t, err, "could not determine app for machine missing")
		hint := flyerr.GetErrorSuggestion(err)
		require.Contains(t, hint, "fly apps list")
		require.Contains(t, hint, "--app APP_NAME")
		require.NotContains(t, hint, "Selected app")
	}
}

func TestMachineTimeoutUnits(t *testing.T) {
	for _, input := range []string{"120", "2m"} {
		f := newLeaseFake(t)
		var execSeconds int
		var stopTimeout time.Duration
		f.ExecFunc = func(_ context.Context, _, _ string, in *fly.MachineExecRequest) (*fly.MachineExecResponse, error) {
			execSeconds = in.Timeout

			return &fly.MachineExecResponse{}, nil
		}
		f.StopFunc = func(_ context.Context, _ string, in fly.StopMachineInput, _ string) error {
			stopTimeout = in.Timeout.Duration

			return nil
		}
		_, err := runCommand(t, newMachineExec(), runMachineExec, f, "--timeout", input, "one", "true")
		require.NoError(t, err)
		require.Equal(t, 120, execSeconds)
		_, err = runCommand(t, newStop(), runMachineStop, f, "--timeout", input, "one")
		require.NoError(t, err)
		require.Equal(t, 2*time.Minute, stopTimeout)
	}
}
