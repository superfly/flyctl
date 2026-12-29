package apps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestMoveReportsMachineUpdateFailures(t *testing.T) {
	denied := errors.New("update denied")
	for _, tc := range []struct {
		name   string
		failed []string
		want   string
	}{
		{"all updated", nil, ""},
		{"one fails, the rest are still updated", []string{"m1"}, "1 of 2 Machine updates failed or could not be confirmed"},
		{"all fail", []string{"m1", "m2"}, "2 of 2 Machine updates failed or could not be confirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Machines start on v1; an accepted update moves them to v2.
			machine := func(id, version string) *fly.Machine {
				return &fly.Machine{ID: id, Version: version, State: fly.MachineStateStopped, Config: &fly.MachineConfig{}}
			}
			var updated []string
			ios, _, _, _ := iostreams.Test()
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), &mock.FlapsClient{
				UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
					updated = append(updated, in.ID)
					if slices.Contains(tc.failed, in.ID) {
						return nil, denied
					}

					return machine(in.ID, "v2"), nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
				GetFunc:  func(_ context.Context, _, id string) (*fly.Machine, error) { return machine(id, "v2"), nil },
			})

			err := updateMovedMachines(ctx, "app", []*fly.Machine{machine("m1", "v1"), machine("m2", "v1")}, true, nil, false)
			require.Equal(t, []string{"m1", "m2"}, updated)
			if tc.want == "" {
				require.NoError(t, err)

				return
			}
			require.ErrorIs(t, err, denied)
			require.ErrorContains(t, err, tc.want)
			for _, id := range tc.failed {
				// Named once: mach.Update's error already carries the ID.
				require.Equal(t, 1, strings.Count(err.Error(), id), err.Error())
			}
		})
	}
}

func TestMoveLeaseBoundsOnlyUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ios, _, _, _ := iostreams.Test()
		m := &fly.Machine{ID: "m1", Version: "v1", LeaseNonce: "held", Config: &fly.MachineConfig{}, State: fly.MachineStateStopped, HostStatus: fly.HostStatusOk}
		next := *m
		next.Version = "v2"
		expires := time.Now().Add(2 * time.Minute)
		var updates, checks int
		ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), &mock.FlapsClient{
			FindLeaseFunc: func(context.Context, string, string) (*fly.MachineLease, error) {
				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "held", Version: m.Version, ExpiresAt: expires.Unix()}}, nil
			},
			UpdateFunc: func(ctx context.Context, _ string, _ fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
				updates++
				require.Equal(t, m.LeaseNonce, nonce)
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.True(t, deadline.Before(expires))

				return &next, nil
			},
			WaitFunc: func(ctx context.Context, _, _ string, _ ...flaps.WaitOption) error {
				// The update was accepted. A slow startup can outlast the original lease.
				time.Sleep(130 * time.Second)

				return ctx.Err()
			},
			GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
				checks++

				return &next, nil
			},
		})
		require.NoError(t, updateMovedMachines(ctx, "app", []*fly.Machine{m}, true, nil, true))
		require.Equal(t, 1, updates)
		require.Equal(t, 1, checks)
	})
}

func TestMoveAppOnMachines(t *testing.T) {
	previous := viper.Get(flyctl.ConfigAppSecretsMinvers)
	t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, previous) })

	for _, tc := range []struct {
		name            string
		badVersions     bool
		releaseErr      error
		slowSetup       bool
		stalledTransfer bool
		machineFailures bool
		missingConfig   bool
		missingListed   bool
		want            string
	}{
		{name: "unreadable secrets version", badVersions: true},
		{name: "missing config after lease refresh", missingConfig: true},
		{name: "missing config on initial list", missingListed: true},
		{name: "transfer timeout then slow first update", stalledTransfer: true, want: "context deadline exceeded"},
		{name: "lease ages during statics lookup", slowSetup: true, releaseErr: errors.New("release unavailable"), want: "release unavailable"},
		{name: "release lookup fails", releaseErr: errors.New("release unavailable"), want: "release unavailable"},
		{name: "statics and Machine updates fail", machineFailures: true, want: "could not load Machines"},
	} {
		run := func(t *testing.T) {
			versions := map[string]any{"app": 41}
			if tc.badVersions {
				// A bad entry for another app can hide our minimum.
				versions["other"] = "broken"
			}
			viper.Set(flyctl.ConfigAppSecretsMinvers, versions)
			machine := func(id, version string) *fly.Machine {
				return &fly.Machine{ID: id, Version: version, HostStatus: fly.HostStatusOk, State: fly.MachineStateStopped, Config: &fly.MachineConfig{Statics: []*fly.Static{{TigrisBucket: "old", GuestPath: "/fly-statics/app/3/0/"}}}}
			}
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), newMove().Flags()), ios)
			var moves, releases int
			grantExpiry := time.Now().Add(120 * time.Second)
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
					return &uiex.Organization{Slug: "source"}, nil
				},
				ListReleasesFunc: func(ctx context.Context, _ string, _ int) ([]uiex.Release, error) {
					releases++
					require.Equal(t, 1, moves)

					if tc.slowSetup {
						time.Sleep(27 * time.Second)
					}
					if tc.stalledTransfer {
						<-ctx.Done()
						return nil, ctx.Err()
					}

					return nil, tc.releaseErr
				},
			})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GenqClientFunc: func() graphql.Client {
					return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
						if req.OpName == "FlyctlConfigCurrentRelease" {
							// Force MoveBucket to fall back to listing Machines for its config.
							require.NoError(t, tc.releaseErr)

							return nil
						}
						require.Equal(t, "ListOrganizationAddOns", req.OpName)
						if tc.slowSetup {
							time.Sleep(95 * time.Second)
						}

						return json.Unmarshal([]byte(`{"organization":{"addOns":{"nodes":[{"name":"old","options":{"public":true},"metadata":{"fly-statics-app-id":"7","fly-statics-tokenized-auth":"test","fly-statics-bucket-name":"old"}}]}}}`), resp.Data)
					})
				},
				MoveAppFunc: func(_ context.Context, app, org string) (*fly.App, error) {
					require.Equal(t, "app", app)
					require.Equal(t, "target", org)
					moves++

					return &fly.App{}, nil
				},
			})

			var calls []string
			var secondExpiry atomic.Int64
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					if moves > 0 {
						return nil, errors.New("could not load Machines")
					}

					machines := []*fly.Machine{machine("m1", "v1"), machine("m2", "v1")}
					if tc.missingListed {
						machines[0].Config = nil
						machines[0].HostStatus = "unreachable"
					}
					machines = append(machines, &fly.Machine{ID: "gone", State: fly.MachineStateDestroyed})
					if tc.machineFailures {
						machines = append([]*fly.Machine{machine("soon", "v1"), machine("changed", "v1")}, machines...)
					}

					return machines, nil
				},
				AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
					version := "v1"
					if tc.missingConfig && id == "m1" {
						version = "v2"
					}

					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "lease-" + id, Version: version, ExpiresAt: grantExpiry.Unix()}}, nil
				},
				RefreshLeaseFunc: func(_ context.Context, _, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
					if tc.slowSetup && time.Until(grantExpiry) > time.Second {
						return nil, errors.New("unavailable")
					}
					if id == "m2" {
						secondExpiry.Store(time.Now().Unix() + int64(*ttl))
					}

					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce}}, nil
				},
				FindLeaseFunc: func(_ context.Context, _, id string) (*fly.MachineLease, error) {
					calls = append(calls, "check "+id)
					lease := &fly.MachineLeaseData{Nonce: "lease-" + id, Version: "v1", ExpiresAt: time.Now().Add(time.Minute).Unix()}
					if tc.stalledTransfer && id == "m2" {
						lease.ExpiresAt = secondExpiry.Load()
					}
					switch id {
					case "soon":
						lease.ExpiresAt = time.Now().Add(2 * time.Second).Unix()
					case "changed":
						lease.Version = "newer"
					}

					return &fly.MachineLease{Status: "success", Data: lease}, nil
				},
				ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
				UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					calls = append(calls, "update "+in.ID)
					require.Equal(t, "lease-"+in.ID, nonce)
					require.Equal(t, new(uint64(41)), in.MinSecretsVersion)

					return machine(in.ID, "v2"), nil
				},
				WaitFunc: func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
					if tc.stalledTransfer && id == "m1" {
						// The second Machine still needs its lease while this one starts.
						time.Sleep(130 * time.Second)
					}
					if tc.machineFailures && id == "m1" {
						return &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: errors.New("wait denied")}
					}

					return nil
				},
				GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
					m := machine(id, "v2")
					if tc.missingConfig {
						m.Config = nil
					}

					return m, nil
				},
			})

			app := &flaps.App{Name: "app", InternalNumericID: 7, Organization: flaps.AppOrganizationInfo{Slug: "source"}}
			org := &uiex.Organization{ID: "target", Name: "org"}
			err := runMoveAppOnMachines(ctx, app, org)
			if tc.slowSetup {
				// A successful POST after expiry can conceal a gap in ownership.
				require.Positive(t, secondExpiry.Load())
				require.Less(t, secondExpiry.Load()-120, grantExpiry.Unix())
			}
			if tc.missingConfig || tc.missingListed {
				require.ErrorContains(t, err, "missing config for Machine m1")
				require.Zero(t, moves)
				require.Empty(t, calls)

				return
			}
			if tc.badVersions {
				require.ErrorContains(t, err, "failed to read the app's secrets version")
				require.Zero(t, moves)
				require.Empty(t, calls)

				return
			}
			require.Equal(t, 1, moves)
			require.Equal(t, 1, releases)
			wantCalls := []string{"check m1", "update m1", "check m2", "update m2"}
			require.ErrorContains(t, err, "moved app to org, but")
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "old bucket")
			if tc.machineFailures {
				require.ErrorContains(t, err, "3 of 4 Machine updates failed or could not be confirmed")
				require.ErrorContains(t, err, "machine m1")
				require.ErrorContains(t, err, "wait denied")
				require.ErrorContains(t, err, "machine soon: lease expired or about to expire")
				require.ErrorContains(t, err, "lease or version changed on machine changed")
				wantCalls = append([]string{"check soon", "check changed"}, wantCalls...)
			}
			require.Equal(t, wantCalls, calls)
			require.ErrorContains(t, err, "fly machine list -a app")
			require.NotContains(t, out.String(), "successfully moved")
		}
		t.Run(tc.name, func(t *testing.T) { synctest.Test(t, run) })
	}
}

func TestMoveStopsUpdatingMachinesWhenCancelled(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx, cancel := context.WithCancel(iostreams.NewContext(t.Context(), ios))
	var updated []string
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
			updated = append(updated, in.ID)
			cancel() // The user presses Ctrl-C during the first update.

			return nil, context.Canceled
		},
	})

	machines := []*fly.Machine{
		{ID: "m1", Config: &fly.MachineConfig{}},
		{ID: "m2", Config: &fly.MachineConfig{}},
		{ID: "m3", Config: &fly.MachineConfig{}},
	}
	err := updateMovedMachines(ctx, "app", machines, true, nil, false)
	require.Equal(t, []string{"m1"}, updated)
	require.ErrorContains(t, err, "3 of 3 Machine updates failed or could not be confirmed")
	require.ErrorContains(t, err, "stopped before updating 2 Machines")
}

// The CLI exits 127 without printing anything for an error that wraps
// context.Canceled, and 126 for DeadlineExceeded. Once the app has moved, the
// user must always see the error, so movedButErr must not wrap either.
func TestMovedButErrIsAlwaysPrinted(t *testing.T) {
	app := &flaps.App{Name: "app"}
	org := &uiex.Organization{Name: "org"}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		err := movedButErr(app, org, fmt.Errorf("1 of 1 Machine updates failed or could not be confirmed:\n%w", cause))
		require.NotErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "moved app to org, but 1 of 1 Machine updates failed or could not be confirmed")
	}
}
