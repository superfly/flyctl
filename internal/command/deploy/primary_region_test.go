package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/deploycontext"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var deprecatedRegions = &flaps.RegionData{Regions: []fly.Region{{Code: "xyz", Deprecated: true}, {Code: "ord"}}}

func TestDeprecatedRegionReplacement(t *testing.T) {
	for _, retries := range []int{0, 1} {
		for _, kind := range []string{"spot", "detach", "create first", "lookup failed", "retained volume"} {
			if retries != 0 && kind == "retained volume" {
				continue
			}
			t.Run(fmt.Sprintf("%s/retries=%d", kind, retries), func(t *testing.T) {
				cmd := New()
				require.NoError(t, cmd.ParseFlags([]string{"--yes"}))
				ctx := flagctx.NewContext(withQuietIOStreams(t.Context()), cmd.Flags())
				old := testFlyLaunchMachine(t.Name())
				old.Region, old.HostStatus, old.Config.Image = "xyz", fly.HostStatusOk, "old"
				t.Cleanup(func() { healthChecksPassed.Delete(old.ID) })
				md := testMachineDeploymentForSetMachines(t, "immediate", []*fly.Machine{old}, nil)
				md.appConfig.HTTPService = nil
				md.appConfig.PrimaryRegion = "ord"
				md.img, md.deployRetries = "new", retries
				md.maxConcurrent, md.maxUnavailable = 1, 1
				md.leaseTimeout, md.leaseDelayBetween, md.waitTimeout = time.Minute, time.Hour, time.Second
				switch kind {
				case "spot", "lookup failed":
					old.Config.Spot = &fly.MachineSpot{MaxPriceFraction: 0.5}
					md.appConfig.HostDedicationID = "new-host"
				case "detach", "retained volume":
					old.Config.Mounts = []fly.MachineMount{{Volume: "vol_old", Name: "data", Path: "/data"}}
				case "create first":
					md.appConfig.HostDedicationID = "new-host"
				}
				live := *old
				refusal := &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New("Region xyz is deprecated and cannot have new resources provisioned. Please consider using an alternate region such as iad")}
				var calls []string
				client := md.flapsClient.(*mock.FlapsClient)
				client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) {
					m := live
					return []*fly.Machine{&m}, nil
				}
				client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
					calls = append(calls, "regions")
					if kind == "lookup failed" {
						return nil, context.DeadlineExceeded
					}
					return deprecatedRegions, nil
				}
				client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) {
					if kind == "retained volume" {
						return []fly.Volume{{ID: "vol_old", Region: "xyz", State: "created"}}, nil
					}
					return []fly.Volume{{Region: "ord", State: "created"}, {Region: "xyz", State: "waiting_for_detach"}}, nil
				}
				client.AcquireLeaseFunc = func(context.Context, string, string, *int) (*fly.MachineLease, error) {
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "held"}}, nil
				}
				client.ReleaseLeaseFunc = func(context.Context, string, string, string) error {
					calls = append(calls, "release")
					return nil
				}
				client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error {
					calls = append(calls, "destroy")
					return nil
				}
				client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					calls = append(calls, "launch:"+in.Region)
					if kind == "retained volume" {
						return &fly.Machine{ID: "replacement", Config: in.Config, LeaseNonce: "new-lease"}, nil
					}
					return nil, refusal
				}
				require.NoError(t, md.setMachinesForDeployment(ctx))
				require.NoError(t, md.validateVolumeConfig(ctx))
				input, err := md.launchInputForUpdate(old)
				require.NoError(t, err)
				require.True(t, input.RequiresReplacement)
				require.Equal(t, "xyz", input.Region)
				err = md.updateExistingMachines(ctx, []*machineUpdateEntry{{leasableMachine: md.machineSet.GetMachines()[0], launchInput: input}})
				switch kind {
				case "retained volume":
					require.NoError(t, err)
					require.Equal(t, []string{"regions", "destroy", "launch:xyz", "release"}, calls)
					return
				case "create first":
					require.Equal(t, []string{"launch:xyz", "release"}, calls)
					require.ErrorIs(t, err, refusal)
				case "lookup failed":
					require.Equal(t, []string{"regions", "release"}, calls)
					require.ErrorContains(t, err, "could not verify")
				default:
					require.Equal(t, []string{"regions", "release"}, calls)
					require.ErrorContains(t, err, "xyz")
					require.True(t, flyerr.IsExpected(err))
				}
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly platform regions")
				require.NotContains(t, flyerr.GetErrorSuggestion(err), "fly deploy --primary-region")
				_, removed := md.updateProgress.Load(old.ID)
				require.False(t, removed)
			})
		}
	}
}

func TestDeprecatedRegionGroupLaunch(t *testing.T) {
	ctx, cleanup := statuslogger.SingleLine(withQuietIOStreams(t.Context()), false)
	defer cleanup(false)
	md := testMachineDeploymentForSetMachines(t, "immediate", nil, nil)
	md.img, md.appConfig.PrimaryRegion = "example", "xyz"
	md.flapsClient.(*mock.FlapsClient).LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
		// The response may omit the canary marker or report a different region.
		return &fly.Machine{ID: in.Name, Region: "ord", Config: &fly.MachineConfig{}}, nil
	}
	canary, err := md.createGroupMachine(ctx, "app", withMeta(metadata{key: "fly_canary", value: "true"}))
	require.NoError(t, err)
	canary.stopRefresh()
	require.Empty(t, md.retainedMachines)

	first, err := md.createGroupMachine(ctx, "app")
	require.NoError(t, err)
	first.stopRefresh()
	require.True(t, md.retainedMachines.hasPeer("", "ord"))
	require.False(t, md.retainedMachines.hasPeer("", "xyz"))
}

func TestDeprecatedRegionSibling(t *testing.T) {
	for _, retries := range []int{0, 1} {
		kinds := []string{"new group", "other region", "in place", "two spot", "filtered gone", "new group gone"}
		if retries > 0 {
			kinds = append(kinds, "canary", "missing on retry", "omitted on retry", "filtered on retry", "filtered moved", "filtered stale", "filtered live")
		}
		for _, kind := range kinds {
			t.Run(fmt.Sprintf("%s/retries=%d", kind, retries), func(t *testing.T) {
				ctx := withQuietIOStreams(t.Context())
				spot := testFlyLaunchMachine(t.Name() + "-spot")
				spot.Region, spot.HostStatus, spot.Config.Image = "xyz", fly.HostStatusOk, "old"
				spot.Config.Spot = &fly.MachineSpot{MaxPriceFraction: 0.5}
				machines := []*fly.Machine{spot}
				if kind != "new group" && kind != "new group gone" && kind != "other region" {
					web := testFlyLaunchMachine(t.Name() + "-web")
					web.Region, web.HostStatus, web.Config.Image = "xyz", fly.HostStatusOk, "old"
					web.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "web"
					if kind == "two spot" {
						web.Config.Spot = spot.Config.Spot
					}
					machines = append(machines, web)
				}
				var live []*fly.Machine
				for _, m := range machines {
					t.Cleanup(func() { healthChecksPassed.Delete(m.ID) })
					snapshot := *m
					live = append(live, &snapshot)
				}
				md := testMachineDeploymentForSetMachines(t, "immediate", machines, nil)
				md.appConfig.HTTPService = nil
				md.appConfig.Processes = map[string]string{"app": "run", "web": "serve"}
				switch kind {
				case "filtered gone", "filtered on retry", "filtered moved", "filtered stale", "filtered live":
					md.processGroups = map[string]bool{"app": true}
				}
				md.appConfig.PrimaryRegion = "xyz"
				md.img, md.deployRetries = "new", retries
				md.maxConcurrent, md.maxUnavailable = 2, 1
				md.leaseTimeout, md.leaseDelayBetween, md.waitTimeout = time.Minute, 15*time.Second, time.Second
				md.skipSmokeChecks, md.skipHealthChecks = true, true
				client := md.flapsClient.(*mock.FlapsClient)
				retryCanary := kind == "missing on retry" || kind == "omitted on retry"
				lists := 0
				client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) {
					lists++
					if kind == "filtered gone" || (retryCanary || kind == "filtered on retry") && lists == 2 {
						return live[:1], nil
					}
					if kind == "filtered moved" {
						live[1].Region = "ord"
					}

					return live, nil
				}
				var launched *fly.Machine
				client.GetFunc = func(_ context.Context, _ string, id string) (*fly.Machine, error) {
					// The first inventory can omit a just-created Machine.
					if kind == "new group" && id == launched.ID {
						return launched, nil
					}
					if (kind == "canary" || kind == "omitted on retry" || kind == "filtered live") && id == live[1].ID {
						return live[1], nil
					}

					return nil, flaps.ErrFlapsNotFound
				}
				client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
				client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
				client.AcquireLeaseFunc = func(context.Context, string, string, *int) (*fly.MachineLease, error) {
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "held"}}, nil
				}
				client.ReleaseLeaseFunc = func(context.Context, string, string, string) error { return nil }
				client.UpdateFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
					if in.Config.Spot != nil {
						if (retryCanary || kind == "filtered on retry") && lists == 1 {
							return nil, errors.New("update failed")
						}
						return nil, errors.New("deploys to this host are temporarily disabled")
					}

					return &fly.Machine{ID: in.ID, Region: in.Region, Config: in.Config}, nil
				}
				var mu sync.Mutex
				var destroyed, created []string
				client.DestroyFunc = func(_ context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
					mu.Lock()
					defer mu.Unlock()
					destroyed = append(destroyed, in.ID)
					return nil
				}
				client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					mu.Lock()
					defer mu.Unlock()
					group, region := in.Config.ProcessGroup(), in.Region
					if kind == "other region" && group == "web" {
						region = "ord"
					}
					created = append(created, group)
					m := &fly.Machine{ID: "new-" + group, Region: region, State: "started", Config: in.Config, LeaseNonce: "new"}
					if group == "web" {
						launched = m
					}
					if kind == "canary" || kind == "omitted on retry" {
						listed := *m
						listed.LeaseNonce = ""
						live[0] = &listed
					}

					return m, nil
				}
				require.NoError(t, md.setMachinesForDeployment(ctx))
				var err error
				if kind == "canary" || retryCanary {
					// Exercise the two update phases after temporary canary cleanup.
					md.strategy = "canary"
					var entries machineUpdateEntries
					for _, lm := range md.machineSet.GetMachines() {
						input, inputErr := md.launchInputForUpdate(lm.Machine())
						require.NoError(t, inputErr)
						entries = append(entries, &machineUpdateEntry{leasableMachine: lm, launchInput: input})
					}
					err = md.updateExistingMachines(ctx, entries)
					if kind == "omitted on retry" {
						require.Equal(t, 3, lists)
					} else {
						require.Equal(t, 2, lists)
					}
				} else {
					err = md.deployMachinesApp(ctx)
				}
				switch kind {
				case "two spot", "other region", "missing on retry", "new group gone", "filtered gone", "filtered on retry", "filtered moved", "filtered stale":
					require.ErrorContains(t, err, "deprecated region xyz")
					require.Empty(t, destroyed)
					require.NotContains(t, created, "app")
					return
				}
				require.NoError(t, err)
				require.Equal(t, []string{spot.ID}, destroyed)
				require.Contains(t, created, "app")
			})
		}
	}
}

func TestDeprecatedRegionRollingSpot(t *testing.T) {
	for _, retries := range []int{0, 1} {
		for _, tc := range []struct {
			name      string
			disabled  []string
			destroyed []string
		}{
			{"first", []string{"a"}, []string{"a"}},
			{"last", []string{"b"}, []string{"b"}},
			{"both", []string{"a", "b"}, []string{"a", "b"}},
			{"different region", []string{"a"}, nil},
			{"separate groups", []string{"a", "b"}, nil},
			{"parallel", []string{"a", "b"}, nil},
			{"rolling queue", []string{"c"}, []string{"c"}},
			{"rolling stop", []string{"b"}, nil},
			{"immediate queue", []string{"c"}, []string{"c"}},
			{"rolling lead", []string{"a"}, []string{"a"}},
			{"rolling follow", []string{"b"}, []string{"b"}},
			{"immediate first", []string{"a"}, []string{"a"}},
			{"immediate last", []string{"b"}, []string{"b"}},
			{"immediate both", []string{"a", "b"}, []string{"a", "b"}},
			{"lost delete", []string{"a", "b"}, []string{"a"}},
			{"failed launch", []string{"a", "b"}, []string{"a"}},
			{"update rejected", []string{"b"}, []string{"b"}},
			{"rejected peer gone", []string{"b"}, nil},
			{"queue rejected", []string{"c"}, []string{"c"}},
			{"rolling retry", []string{"b"}, []string{"b"}},
			{"immediate retry", []string{"b"}, []string{"b"}},
			{"relisted after delete", []string{"a", "b"}, []string{"b"}},
			{"relisted after lost reply", []string{"a", "b"}, []string{"b"}},
			{"relisted after rejection", []string{"a", "b"}, []string{"b", "a", "b"}},
			{"stale tag", []string{"a", "b"}, []string{"a"}},
			{"stale tag lost reply", []string{"a", "b"}, []string{"a"}},
			{"stopped peer", []string{"a", "b"}, nil},
			{"temporary", []string{"a"}, nil},
			{"replacement elsewhere", []string{"a", "b"}, []string{"a"}},
			{"create first elsewhere", []string{"a", "b"}, []string{"a"}},
			{"replacement gone", []string{"a", "b"}, []string{"a"}},
			{"immediate gone", []string{"a", "b"}, []string{"a"}},
			{"parallel gone", []string{"a", "b"}, []string{"a"}},
			{"parallel live", []string{"a", "b"}, []string{"a", "b"}},
			{"canary first", []string{"a"}, []string{"a"}},
			{"canary last", []string{"b"}, []string{"b"}},
			{"canary parallel", []string{"b"}, []string{"b"}},
			{"canary peer gone", []string{"a"}, nil},
			{"retry region lookup", []string{"a"}, []string{"a"}},
			{"retry volume lookup", []string{"a"}, []string{"a"}},
		} {
			retryLookup := tc.name == "retry region lookup" || tc.name == "retry volume lookup"
			retryApplied := tc.name == "rolling retry" || tc.name == "immediate retry"
			staleTag := tc.name == "stale tag" || tc.name == "stale tag lost reply"
			relisted := staleTag || tc.name == "relisted after delete" || tc.name == "relisted after lost reply" || tc.name == "relisted after rejection"
			if retries == 0 && (tc.name == "canary peer gone" || tc.name == "canary parallel" || retryLookup || retryApplied || relisted) {
				continue
			}
			if retries > 0 {
				switch tc.name {
				case "rolling lead", "rolling follow", "lost delete", "failed launch", "update rejected", "rejected peer gone", "queue rejected":
					continue
				}
			}
			t.Run(fmt.Sprintf("%s/retries=%d", tc.name, retries), func(t *testing.T) {
				ctx := withQuietIOStreams(t.Context())
				a, b := testFlyLaunchMachine("a"), testFlyLaunchMachine("b")
				machines := []*fly.Machine{a, b}
				if tc.name == "rolling queue" || tc.name == "immediate queue" || tc.name == "queue rejected" || tc.name == "rolling stop" {
					// With two workers, c starts only after a or b has completed.
					machines = append(machines, testFlyLaunchMachine("c"))
				}
				for _, m := range machines {
					m.Region, m.Version, m.HostStatus, m.Config.Image = "xyz", "v1", fly.HostStatusOk, "old"
					m.Config.Spot = &fly.MachineSpot{MaxPriceFraction: 0.5}
					t.Cleanup(func() { healthChecksPassed.Delete(m.ID) })
				}
				if (tc.name == "parallel" || tc.name == "rolling queue") && retries == 0 {
					// Rolling updates the first Machine alone. Put it in another
					// region so a and b can overlap without a regional survivor.
					lead := testFlyLaunchMachine("0")
					lead.Region, lead.Version, lead.HostStatus, lead.Config.Image = "ord", "v1", fly.HostStatusOk, "old"
					machines = append(machines, lead)
				}
				md := testMachineDeploymentForSetMachines(t, "rolling", machines, nil)
				md.appConfig.HTTPService = nil
				md.appConfig.Processes = map[string]string{"app": "run"}
				md.img, md.deployRetries, md.maxUnavailable = "new", retries, 1
				md.leaseTimeout, md.leaseDelayBetween, md.waitTimeout = time.Minute, 15*time.Second, time.Second
				md.skipSmokeChecks, md.skipHealthChecks = true, true
				var released chan struct{}
				if relisted {
					md.deployRetryBackoff = func(int) time.Duration { return 0 }
					md.strategy = "immediate"
				}
				switch tc.name {
				case "rolling stop":
					a.Region, machines[2].Region = "ord", "ord"
				case "canary first", "canary last", "canary parallel", "canary peer gone":
					md.strategy, md.appConfig.PrimaryRegion = "canary", "xyz"
					ctx = flapsutil.NewContextWithClient(ctx, md.flapsClient)
					if tc.name == "canary parallel" {
						md.maxUnavailable = 2
					}
				case "immediate gone", "parallel gone", "parallel live":
					a.Config.Spot = nil
					released = make(chan struct{})
					if tc.name == "immediate gone" {
						md.strategy, md.maxConcurrent = "immediate", 1
					} else {
						md.maxUnavailable = 2
					}
				case "different region", "retry region lookup", "retry volume lookup":
					b.Region = "ord"
				case "separate groups":
					b.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "web"
					md.appConfig.Processes["web"] = "serve"
				case "immediate first", "immediate last", "immediate both", "lost delete", "failed launch", "update rejected", "rejected peer gone":
					md.strategy, md.maxConcurrent, md.maxUnavailable = "immediate", 1, DefaultMaxUnavailable
				case "immediate retry", "immediate queue", "queue rejected":
					md.strategy, md.maxUnavailable, md.maxConcurrent = "immediate", 2, 2
				case "parallel", "rolling lead", "rolling follow", "rolling retry", "rolling queue":
					md.maxUnavailable = 2
				case "stopped peer":
					b.State = fly.MachineStateStopped
				case "create first elsewhere":
					a.Config.Spot = nil
				case "temporary":
					b.Config.AutoDestroy = true
				}
				live := make([]fly.Machine, len(machines))
				for i, m := range machines {
					live[i] = *m
				}
				first := &live[0]
				lists := 0
				var applied *fly.Machine
				client := md.flapsClient.(*mock.FlapsClient)
				client.ListFunc = func(context.Context, string, string) ([]*fly.Machine, error) {
					lists++
					// After a rollback, a later list can replay the original
					// success even though a has since been deleted.
					if staleTag && lists > 2 {
						return []*fly.Machine{applied, &live[1]}, nil
					}
					var result []*fly.Machine
					for _, m := range live {
						result = append(result, &m)
					}

					return result, nil
				}
				client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
				client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
				client.FindLeaseFunc = func(_ context.Context, _, id string) (*fly.MachineLease, error) {
					version := "v1"
					if id == first.ID {
						version = first.Version
					}
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Version: version, Nonce: "held", ExpiresAt: time.Now().Add(time.Minute).Unix()}}, nil
				}
				client.AcquireLeaseFunc = func(ctx context.Context, app, id string, _ *int) (*fly.MachineLease, error) {
					return client.FindLease(ctx, app, id)
				}
				client.RefreshLeaseFunc = func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce, Version: "v1", ExpiresAt: time.Now().Add(time.Minute).Unix()}}, nil
				}
				client.ReleaseLeaseFunc = func(_ context.Context, _, id, _ string) error {
					if released != nil && id == "new-a" {
						close(released)
					}
					return nil
				}
				client.WaitFunc = func(context.Context, string, string, ...flaps.WaitOption) error { return nil }
				client.StartFunc = func(context.Context, string, string, string) (*fly.MachineStartResponse, error) { return nil, nil }
				client.UncordonFunc = func(context.Context, string, string, string) error { return nil }
				client.GetFunc = func(_ context.Context, _ string, id string) (*fly.Machine, error) {
					if id == "b" && tc.name == "relisted after rejection" {
						return &live[1], nil
					}
					if id == "a" && staleTag && lists > 2 ||
						id == "b" && tc.name == "relisted after lost reply" ||
						id == "new-a" && (tc.name == "replacement gone" || tc.name == "parallel gone" || tc.name == "immediate gone") ||
						id == "b" && tc.name == "canary peer gone" || id == "a" && tc.name == "rejected peer gone" {
						return nil, flaps.ErrFlapsNotFound
					}

					return &fly.Machine{ID: id, Version: "v2", Region: "xyz", State: "started", Config: &fly.MachineConfig{}}, nil
				}
				client.UpdateFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
					if staleTag && in.ID == "b" && lists == 1 ||
						(tc.name == "update rejected" || tc.name == "rejected peer gone") && in.ID == "a" ||
						tc.name == "queue rejected" && in.ID != "c" {
						return nil, &flaps.FlapsError{ResponseStatusCode: 422, OriginalError: errors.New(tc.name)}
					}
					if in.ID == "b" && released != nil {
						// The original is gone and the replacement is no longer leased.
						select {
						case <-released:
						case <-time.After(3 * time.Second):
							return nil, errors.New("replacement lease was not released")
						}
					}
					// The retry list still shows both originals. This time a
					// also hits a disabled host, before b gets another turn.
					firstUpdate := relisted && in.ID == "a" && lists == 1
					if slices.Contains(tc.disabled, in.ID) && !firstUpdate {
						return nil, errors.New("deploys to this host are temporarily disabled")
					}

					m := fly.Machine{ID: in.ID, Region: in.Region, Version: "v2", Config: in.Config, State: "started"}
					if staleTag {
						applied = &m
					}
					if md.strategy == "canary" && in.ID == "a" {
						*first = m
					}

					return &m, nil
				}
				var destroyed []string
				client.DestroyFunc = func(_ context.Context, _ string, in fly.RemoveMachineInput, _ string) error {
					if in.ID != "temp" {
						destroyed = append(destroyed, in.ID)
					}
					if tc.name == "lost delete" || tc.name == "stale tag lost reply" && in.ID == "a" {
						return errors.New("lost delete response")
					}
					if in.ID == "b" && lists == 1 {
						switch tc.name {
						case "relisted after lost reply":
							return errors.New("lost delete response")
						case "relisted after rejection":
							return &flaps.FlapsError{ResponseStatusCode: 422, OriginalError: errors.New("delete rejected")}
						}
					}

					return nil
				}
				client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					if tc.name == "relisted after delete" && lists == 1 || tc.name == "stale tag" && lists == 2 {
						return nil, &flaps.FlapsError{ResponseStatusCode: 422, OriginalError: errors.New("launch failed")}
					}
					if tc.name == "failed launch" {
						return nil, errors.New("failed launch")
					}
					if in.Config.Metadata["fly_canary"] == "true" {
						return &fly.Machine{ID: "temp", Region: in.Region, Version: "v1", Config: in.Config, State: "started", LeaseNonce: "temp"}, nil
					}
					if tc.name == "replacement elsewhere" || tc.name == "create first elsewhere" {
						in.Region = "ord"
					}

					m := fly.Machine{ID: "new-" + in.ID, Region: in.Region, Version: "v2", Config: in.Config, State: "started", LeaseNonce: "new"}
					if md.strategy == "canary" && in.ID == "a" {
						*first = m
						first.LeaseNonce = ""
					}

					return &m, nil
				}
				if retryLookup {
					md.maxUnavailable = 2
					interruptReplacementLookup(t, client, tc.name == "retry volume lookup")
				}
				if retryApplied {
					retryAfterSpotUpdate(t, client, first)
				}
				require.NoError(t, md.setMachinesForDeployment(ctx))
				err := md.deployMachinesApp(ctx)
				if tc.name == "relisted after rejection" {
					require.NoError(t, err)
				} else if relisted {
					require.Equal(t, 3, lists)
					switch tc.name {
					case "relisted after delete":
						require.ErrorContains(t, err, "launch failed")
					case "relisted after lost reply":
						require.ErrorContains(t, err, "lost delete response")
					default:
						require.ErrorContains(t, err, tc.name)
					}
				} else if tc.name == "update rejected" || tc.name == "queue rejected" {
					require.ErrorContains(t, err, tc.name)
					require.NotContains(t, err.Error(), "deprecated region")
				} else if len(tc.disabled) == len(tc.destroyed) {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "deprecated region xyz")
					if tc.name == "rolling stop" {
						require.NotErrorIs(t, err, context.Canceled)
						require.Contains(t, flyerr.GetErrorSuggestion(err), "fly platform regions")
					}
				}
				if tc.name == "lost delete" || tc.name == "failed launch" || tc.name == "rejected peer gone" {
					require.ErrorContains(t, err, tc.name)
				}
				require.Equal(t, tc.destroyed, destroyed)
			})
		}
	}
}

// Fail b once after a's update has been applied. The refreshed inventory
// includes that update, so a must stay in place when b needs a replacement.
func retryAfterSpotUpdate(t *testing.T, client *mock.FlapsClient, first *fly.Machine) {
	t.Helper()
	applied := make(chan struct{})
	update := client.UpdateFunc
	failed := false
	client.UpdateFunc = func(ctx context.Context, app string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
		if in.ID == "a" {
			if first.Version == "v2" {
				return nil, errors.New("repeated an applied Spot update")
			}
			m, err := update(ctx, app, in, nonce)
			if err == nil {
				*first = *m
				close(applied)
			}

			return m, err
		}
		if !failed {
			failed = true
			select {
			case <-applied:
				return nil, errors.New("update failed")
			case <-time.After(3 * time.Second):
				return nil, errors.New("first update did not finish")
			}
		}

		return update(ctx, app, in, nonce)
	}
}

// Fail the other update only when the first worker is inside the lookup.
// Recovery must read the interrupted inventory again before deleting a.
func interruptReplacementLookup(t *testing.T, client *mock.FlapsClient, volume bool) {
	t.Helper()
	started := make(chan struct{})
	reads := 0
	lookup := func(ctx context.Context) error {
		reads++
		if reads == 1 {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}

		return nil
	}
	t.Cleanup(func() { require.Equal(t, 2, reads) })
	if volume {
		client.GetVolumesFunc = func(ctx context.Context, _ string) ([]fly.Volume, error) {
			return []fly.Volume{{State: "created", Region: "xyz"}}, lookup(ctx)
		}
	} else {
		client.GetRegionsFunc = func(ctx context.Context) (*flaps.RegionData, error) {
			return &flaps.RegionData{Regions: []fly.Region{{Code: "xyz"}}}, lookup(ctx)
		}
	}
	update := client.UpdateFunc
	failed := false
	client.UpdateFunc = func(ctx context.Context, app string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
		if in.ID == "b" && !failed {
			failed = true
			select {
			case <-started:
				return nil, errors.New("update failed")
			case <-time.After(3 * time.Second):
				return nil, errors.New("replacement lookup did not start")
			}
		}

		return update(ctx, app, in, nonce)
	}
}

func TestDeprecatedRegionInterruptedGroup(t *testing.T) {
	for _, lookup := range []string{"regions", "volumes"} {
		for _, cause := range []error{errors.New("update failed"), &unrecoverableError{err: errors.New("machine check failed")}} {
			t.Run(lookup+"/"+cause.Error(), func(t *testing.T) {
				md := testMachineDeploymentForSetMachines(t, "rolling", nil, nil)
				client := md.flapsClient.(*mock.FlapsClient)
				owner, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
					if lookup == "regions" {
						cancel(cause)
						return nil, context.Canceled
					}
					return deprecatedRegions, nil
				}
				client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) {
					if lookup == "volumes" {
						cancel(cause)
						return nil, context.Canceled
					}
					return nil, nil
				}
				require.ErrorIs(t, md.checkReplacementRegion(owner, "a", "xyz"), context.Canceled)
				// A different group may finish first and determine whether the
				// deployment retries. It must report the original failure.
				err := md.checkReplacementRegion(t.Context(), "b", "xyz")
				require.ErrorIs(t, err, cause)
				require.NotErrorIs(t, err, context.Canceled)
				var fatal *unrecoverableError
				require.Equal(t, errors.As(cause, &fatal), errors.As(err, &fatal))
			})
		}
	}
}

func TestDeprecatedRegionRollingCancellation(t *testing.T) {
	for _, kind := range []string{"queued", "in flight", "user"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(withQuietIOStreams(t.Context()), 5*time.Second)
			defer cancel()
			machines := []*fly.Machine{testFlyLaunchMachine("a"), testFlyLaunchMachine("b1"), testFlyLaunchMachine("b2"), testFlyLaunchMachine("b3")}
			for _, m := range machines {
				m.HostStatus, m.Config.Image, m.Region = fly.HostStatusOk, "old", "ord"
			}
			a := machines[0]
			a.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "worker"
			a.Config.Spot, a.Region = &fly.MachineSpot{MaxPriceFraction: 0.5}, "xyz"
			md := testMachineDeploymentForSetMachines(t, "rolling", machines, nil)
			md.appConfig.HTTPService = nil
			md.appConfig.Processes = map[string]string{"app": "run", "worker": "work"}
			md.img, md.maxUnavailable = "new", 1
			md.skipSmokeChecks, md.skipHealthChecks = true, true
			md.leaseTimeout, md.leaseDelayBetween, md.waitTimeout = time.Minute, 15*time.Second, time.Second
			if kind == "in flight" {
				md.maxUnavailable = 2
			}
			client := md.flapsClient.(*mock.FlapsClient)
			client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
			client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
			client.AcquireLeaseFunc = func(context.Context, string, string, *int) (*fly.MachineLease, error) {
				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "held"}}, nil
			}
			client.ReleaseLeaseFunc = func(context.Context, string, string, string) error { return nil }
			client.WaitFunc = func(context.Context, string, string, ...flaps.WaitOption) error { return nil }
			deleting, updating := make(chan struct{}), make(chan struct{})
			var cutover context.Context
			client.UpdateFunc = func(call context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
				switch in.ID {
				case "a":
					select {
					case <-deleting:
					case <-call.Done():
						return nil, call.Err()
					}
					if kind == "in flight" {
						select {
						case <-updating:
						case <-call.Done():
							return nil, call.Err()
						}
					}
					if kind == "user" {
						cancel()
						return nil, call.Err()
					}
				case "b1":
					return &fly.Machine{ID: in.ID, Region: in.Region, Config: in.Config, State: "started"}, nil
				case "b2":
					cutover = call
				case "b3":
					close(updating)
					<-call.Done()
					return nil, call.Err()
				}

				return nil, errors.New("deploys to this host are temporarily disabled")
			}
			client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
				return &fly.Machine{ID: "staged", Region: in.Region, Config: in.Config, State: "stopped", LeaseNonce: "new"}, nil
			}
			client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error {
				close(deleting)
				<-cutover.Done()
				return flaps.ErrFlapsNotFound
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			err := md.deployMachinesApp(ctx)
			require.ErrorContains(t, err, "leaving replacement staged stopped and cordoned")
			if kind == "user" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NotErrorIs(t, err, context.Canceled)
				require.ErrorContains(t, err, "deprecated region xyz")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "fly platform regions")
			}
		})
	}
}

func TestDeprecatedRegionPeerFinishedDuringLookup(t *testing.T) {
	md := testMachineDeploymentForSetMachines(t, "immediate", nil, nil)
	md.beginReplacementBatch(nil)
	client := md.flapsClient.(*mock.FlapsClient)
	peer := testFlyLaunchMachine("peer")
	peer.Region = "xyz"
	client.GetRegionsFunc = func(ctx context.Context) (*flaps.RegionData, error) {
		// A parallel update completed in place and still owns its lease.
		md.replacements.completed(ctx, peer, peer, true)
		return deprecatedRegions, nil
	}
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
	require.NoError(t, md.checkReplacementRegion(t.Context(), "target", "xyz"))
}

func TestDeprecatedRegionStaleVolume(t *testing.T) {
	md := testMachineDeploymentForSetMachines(t, "immediate", nil, nil)
	client := md.flapsClient.(*mock.FlapsClient)
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) {
		return []fly.Volume{{State: "created", Region: "xyz"}}, nil
	}
	md.beginReplacementBatch(nil)
	require.NoError(t, md.checkReplacementRegion(t.Context(), "target", "xyz"))
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
	md.beginReplacementBatch(nil)
	require.ErrorContains(t, md.checkReplacementRegion(t.Context(), "target", "xyz"), "deprecated region xyz")
}

func TestDeprecatedRegionGroupRemoval(t *testing.T) {
	for _, kind := range []string{"gone", "kept", "volume gone", "update-only gone", "update-only kept", "open"} {
		t.Run(kind, func(t *testing.T) {
			old, peer := testFlyLaunchMachine("old"), testFlyLaunchMachine("web")
			old.Region, peer.Region = "xyz", "xyz"
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "old"
			peer.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "web"
			peer.State = fly.MachineStateStopped
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, peer}, nil)
			md.appConfig.PrimaryRegion = "xyz"
			md.excludeMachines = map[string]bool{peer.ID: true}
			md.updateOnly = kind == "update-only gone" || kind == "update-only kept"
			if md.updateOnly || kind == "volume gone" {
				peer.Region = "ord"
			}
			client := md.flapsClient.(*mock.FlapsClient)
			ctx := flapsutil.NewContextWithClient(withQuietIOStreams(t.Context()), client)
			client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
				if kind == "open" {
					return &flaps.RegionData{Regions: []fly.Region{{Code: "xyz"}}}, nil
				}
				return deprecatedRegions, nil
			}
			client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
			client.GetFunc = func(_ context.Context, _, id string) (*fly.Machine, error) {
				require.Equal(t, peer.ID, id)
				if kind == "kept" || kind == "update-only kept" {
					return peer, nil
				}
				return nil, flaps.ErrFlapsNotFound
			}
			stopped := errors.New("stop at first delete")
			client.DestroyFunc = func(context.Context, string, fly.RemoveMachineInput, string) error { return stopped }
			if kind == "volume gone" {
				md.volumeRegions = map[string]bool{"xyz": true}
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			require.NoError(t, md.checkPrimaryRegion(ctx))
			err := md.deployMachinesApp(ctx)
			switch kind {
			case "update-only gone":
				require.ErrorContains(t, err, "--update-only")
			case "gone", "volume gone":
				require.ErrorContains(t, err, "deprecated region xyz")
			default:
				require.ErrorIs(t, err, stopped)
			}
		})
	}
}

func TestDeprecatedRegionPartialCanary(t *testing.T) {
	m := testFlyLaunchMachine("partial")
	m.HostStatus = fly.HostStatusUnreachable
	m.IncompleteConfig, m.Config = m.Config, nil
	m.IncompleteConfig.Guest = &fly.MachineGuest{CPUs: 2, CPUKind: "shared", MemoryMB: 512}
	md := testMachineDeploymentForSetMachines(t, "canary", []*fly.Machine{m}, nil)
	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	require.Equal(t, m.IncompleteConfig.Guest, md.inferCanaryGuest("app"))
	require.Equal(t, md.machineGuest, md.inferCanaryGuest("worker"))
}

func TestDeprecatedRegionConcurrentReplacements(t *testing.T) {
	md := testMachineDeploymentForSetMachines(t, "immediate", nil, nil)
	client := md.flapsClient.(*mock.FlapsClient)
	catalogs, volumes := 0, 0
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
		catalogs++
		return deprecatedRegions, nil
	}
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) {
		volumes++
		return nil, nil
	}
	var wg sync.WaitGroup
	var errs [4]error
	for i := range errs {
		wg.Go(func() { errs[i] = md.checkReplacementRegion(t.Context(), fmt.Sprint(i), "xyz") })
	}
	wg.Wait()
	for _, err := range errs {
		require.ErrorContains(t, err, "deprecated region xyz")
	}
	require.NoError(t, md.checkReplacementRegion(t.Context(), "open", "ord"))
	require.Equal(t, 1, catalogs)
	require.Equal(t, 1, volumes)
}

func TestDeprecatedRegionBlueGreen(t *testing.T) {
	refusal := &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New("Region xyz is deprecated and cannot have new resources provisioned. Please use an alternative region (see `fly platform regions`).")}
	client := &mockFlapsClient{}
	posts := 0
	client.LaunchFunc = func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
		posts++
		return nil, refusal
	}
	bg := newBlueGreenStrategy(client, 1)
	bg.blueMachines[0].launchInput.Region = "xyz"
	err := bg.Deploy(t.Context())
	require.ErrorIs(t, err, ErrCreateGreenMachine)
	require.ErrorIs(t, err, refusal)
	require.NoError(t, bg.Rollback(t.Context(), err))
	require.Empty(t, client.destroyCalls)
	require.Equal(t, 1, posts)
	require.Contains(t, flyerr.GetErrorSuggestion(err), "fly platform regions")
	require.NotContains(t, flyerr.GetErrorSuggestion(err), "fly deploy --primary-region")
}

func TestDeprecatedRegionCreates(t *testing.T) {
	const message = "Region xyz is deprecated and cannot have new resources provisioned. Please consider using an alternate region such as iad"
	for _, tc := range []struct {
		name       string
		cfg        appconfig.Config
		updateOnly bool
		want       []string
	}{
		{"new group", appconfig.Config{}, false, []string{"regions", "ips", "release", "running", "app:xyz", "failed"}},
		{"release command", appconfig.Config{Deploy: &appconfig.Deploy{ReleaseCommand: "true"}}, true, []string{"regions", "ips", "release", "running", "fly_app_release_command:xyz", "failed"}},
		{"seed volume", appconfig.Config{Mounts: []appconfig.Mount{{Source: "data", Destination: "/data"}}}, true, []string{"regions", "ips", "volume:xyz"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, out, stderr := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = flagctx.NewContext(ctx, New().Flags())
			ctx = config.NewContext(ctx, &config.Config{})
			refusal := &flaps.FlapsError{ResponseStatusCode: http.StatusBadRequest, OriginalError: errors.New(message)}
			var calls []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListFlyAppsMachinesFunc: func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) { return nil, nil, nil },
				ListActiveFunc:          func(context.Context, string) ([]*fly.Machine, error) { return nil, nil },
				GetVolumesFunc:          func(context.Context, string) ([]fly.Volume, error) { return nil, nil },
				GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
					calls = append(calls, "regions")
					return deprecatedRegions, nil
				},
				GetIPAssignmentsFunc: func(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
					calls = append(calls, "ips")
					return &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{{IP: "::1"}}}, nil
				},
				CreateVolumeFunc: func(_ context.Context, _ string, in fly.CreateVolumeRequest) (*fly.Volume, error) {
					calls = append(calls, "volume:"+in.Region)
					return nil, refusal
				},
				LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					calls = append(calls, in.Config.ProcessGroup()+":"+in.Region)
					return nil, fmt.Errorf("launch: %w", refusal)
				},
				GetAppFunc: func(context.Context, string) (*flaps.App, error) { return nil, errors.New("no log stream") },
			})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				CreateReleaseFunc: func(context.Context, uiex.CreateReleaseRequest) (*uiex.Release, error) {
					calls = append(calls, "release")
					return &uiex.Release{}, nil
				},
				UpdateReleaseFunc: func(_ context.Context, _, status string, _ any) (*uiex.Release, error) {
					calls = append(calls, status)
					return &uiex.Release{}, nil
				},
			})
			tc.cfg.AppName = "sample"
			tc.cfg.PrimaryRegion = "ord"
			tc.cfg.HTTPService = &appconfig.HTTPService{InternalPort: 8080}
			md, err := NewMachineDeployment(appconfig.WithConfig(ctx, &tc.cfg), MachineDeploymentArgs{
				App: &flaps.App{Name: "sample"}, DeploymentImage: "example", PrimaryRegionFlag: "xyz", UpdateOnly: tc.updateOnly,
			})
			if err == nil {
				err = md.DeployMachinesApp(ctx)
			}
			require.ErrorIs(t, err, refusal)
			require.ErrorContains(t, err, "such as iad")
			require.Equal(t, tc.want, calls)
			require.Contains(t, stderr.String(), "xyz is deprecated")
			require.NotContains(t, out.String(), "Warning: Primary region")
			hint := flyerr.GetErrorSuggestion(err)
			require.Contains(t, hint, "fly platform regions")
			require.Contains(t, hint, "primary_region")
			require.Contains(t, hint, "fly deploy --primary-region")
		})
	}
}

func TestDeployPrimaryRegion(t *testing.T) {
	app := testProcessGroupMachine("one", "ord", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"})
	for _, tc := range []struct {
		name      string
		configure func(*machineDeployment)
		lookup    bool
	}{
		{"in-place update", func(*machineDeployment) {}, false},
		{"skipped release", func(md *machineDeployment) {
			md.appConfig.Deploy = &appconfig.Deploy{ReleaseCommand: "true"}
			md.skipReleaseCommand = true
		}, false},
		{"canary", func(md *machineDeployment) { md.strategy = "canary" }, true},
		{"restart", func(md *machineDeployment) { md.strategy = "canary"; md.restartOnly = true }, false},
		{"new worker", func(md *machineDeployment) {
			md.appConfig.Processes = map[string]string{"app": "web", "worker": "work"}
		}, true},
		{"update only", func(md *machineDeployment) {
			md.appConfig.Processes = map[string]string{"app": "web", "worker": "work"}
			md.updateOnly = true
		}, false},
		{"local resource", func(md *machineDeployment) { md.strategy = "canary"; md.appConfig.PrimaryRegion = "ord" }, false},
		{"bluegreen inventory already read", func(md *machineDeployment) {
			md.strategy = "bluegreen"
			md.appConfig.Processes = map[string]string{"app": "web", "worker": "work"}
			md.inventoryRegions = deprecatedRegions
		}, false},
		{"placement expression", func(md *machineDeployment) { md.strategy = "canary"; md.appConfig.PrimaryRegion = "xyz,ord" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{app}, nil)
			md.appConfig.PrimaryRegion = "xyz"
			require.NoError(t, md.setMachinesForDeployment(t.Context()))
			tc.configure(md)
			reads := 0
			md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
				reads++
				return deprecatedRegions, nil
			}
			require.NoError(t, md.checkPrimaryRegion(t.Context()))
			require.Equal(t, tc.lookup, reads > 0)
		})
	}
}

func TestDeployRegionAdvice(t *testing.T) {
	const message = "Region xyz is deprecated and cannot have new resources provisioned. Please use an alternative region (see `fly platform regions`)."
	cmd := New()
	require.NoError(t, cmd.ParseFlags([]string{"--from-manifest", "deploy.json"}))
	ctx := flagctx.NewContext(t.Context(), cmd.Flags())
	refusal := &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New(message)}
	require.Contains(t, flyerr.GetErrorSuggestion(withRegionAdvice(ctx, refusal)), "Regenerate")
	for _, err := range []error{
		errors.New(message),
		&flaps.FlapsError{ResponseStatusCode: 500, OriginalError: errors.New(message)},
		&flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New("insufficient capacity")},
	} {
		require.Same(t, err, withRegionAdvice(ctx, err))
	}
	require.Same(t, refusal, withRegionAdvice(context.WithValue(ctx, deploycontext.IsFirstLaunchKey, true), refusal))
}

func TestDeprecatedRegionGroupChange(t *testing.T) {
	old := testProcessGroupMachine("existing", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "old"})
	md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old}, nil)
	md.appConfig.PrimaryRegion = "xyz"
	client := md.flapsClient.(*mock.FlapsClient)
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	ctx := flagctx.NewContext(iostreams.NewContext(t.Context(), md.io), New().Flags())
	ctx = flapsutil.NewContextWithClient(ctx, client)
	ctx = appconfig.WithConfig(ctx, md.appConfig)
	md.appConfig.HTTPService = nil
	releases := 0
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{CreateReleaseFunc: func(context.Context, uiex.CreateReleaseRequest) (*uiex.Release, error) {
		releases++
		return &uiex.Release{}, nil
	}})
	args := MachineDeploymentArgs{App: md.app, DeploymentImage: "example"}
	_, err := NewMachineDeployment(ctx, args)
	require.ErrorContains(t, err, "remove existing Machines")
	require.Contains(t, flyerr.GetErrorSuggestion(err), "old process groups")
	require.Zero(t, releases)

	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
		return &flaps.RegionData{Regions: []fly.Region{{Code: "ord"}}}, nil
	}
	_, err = NewMachineDeployment(ctx, args)
	require.ErrorContains(t, err, "could not verify")
	require.Zero(t, releases)

	// Only adding the new group leaves the previous Machine in place.
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	args.ProcessGroups = map[string]bool{"app": true}
	_, err = NewMachineDeployment(ctx, args)
	require.NoError(t, err)
	require.Equal(t, 1, releases)
}

func TestDeprecatedRegionKeptGroup(t *testing.T) {
	old := testProcessGroupMachine("old", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "old"})
	web := testFlyLaunchMachine("web")
	web.Region = "xyz"
	md := testMachineDeploymentForSetMachines(t, "rolling", []*fly.Machine{old, web}, nil)
	md.appConfig.PrimaryRegion = "xyz"
	md.appConfig.Processes = map[string]string{"app": "serve", "worker": "work"}
	client := md.flapsClient.(*mock.FlapsClient)
	client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
	client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	require.NoError(t, md.checkPrimaryRegion(t.Context()))

	web.Config.Metadata["fly_canary"] = "true"
	require.ErrorContains(t, md.checkPrimaryRegion(t.Context()), "remove existing Machines")
	delete(web.Config.Metadata, "fly_canary")
	web.Config.AutoDestroy = true
	require.ErrorContains(t, md.checkPrimaryRegion(t.Context()), "remove existing Machines")
}

func TestDeprecatedRegionSurvivingResources(t *testing.T) {
	for _, tc := range []string{"excluded Machine", "mounted volume", "unattached volume"} {
		t.Run(tc, func(t *testing.T) {
			old := testProcessGroupMachine("old", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "old"})
			machines := []*fly.Machine{old}
			switch tc {
			case "excluded Machine":
				machines = append(machines, testProcessGroupMachine("keep", "xyz", map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "db"}))
			case "mounted volume":
				old.Config.Mounts = []fly.MachineMount{{Volume: "vol_keep", Name: "data", Path: "/data"}}
			}
			md := testMachineDeploymentForSetMachines(t, "rolling", machines, nil)
			md.excludeMachines = map[string]bool{"keep": true}
			md.appConfig.PrimaryRegion = "xyz"
			md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
			md.flapsClient.(*mock.FlapsClient).GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) {
				require.NotEqual(t, "excluded Machine", tc, "the excluded Machine is sufficient on its own")
				return []fly.Volume{{Name: "data", Region: "xyz", State: "created", HostStatus: "ok"}}, nil
			}
			require.NoError(t, md.setMachinesForDeployment(t.Context()))
			if tc == "unattached volume" {
				md.appConfig.Mounts = []appconfig.Mount{{Source: "data", Destination: "/data"}}
				require.NoError(t, md.setVolumes(t.Context()))
			}
			diff := md.resolveProcessGroupChanges()
			require.Len(t, diff.machinesToRemove, 1)
			require.True(t, diff.groupsNeedingMachines["app"])
			require.NoError(t, md.checkPrimaryRegion(t.Context()))
			require.NoError(t, md.checkReplacementRegion(t.Context(), old.ID, "xyz"))
		})
	}
}

func TestDeprecatedRegionLookupFailure(t *testing.T) {
	md := testMachineDeploymentForSetMachines(t, "rolling", nil, nil)
	md.appConfig.PrimaryRegion = "xyz"
	require.NoError(t, md.setMachinesForDeployment(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(lookup context.Context) (*flaps.RegionData, error) {
		_, bounded := lookup.Deadline()
		require.True(t, bounded)
		return nil, context.DeadlineExceeded
	}
	require.NoError(t, md.checkPrimaryRegion(ctx))
	md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
		cancel()
		return nil, context.Canceled
	}
	require.ErrorIs(t, md.checkPrimaryRegion(ctx), context.Canceled)
}
