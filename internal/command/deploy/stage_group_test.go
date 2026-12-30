package deploy

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/ctrlc"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
)

func TestStageGroup(t *testing.T) {
	for _, kind := range []string{"allowed", "replacement clock behind", "renewal retry", "clock drift", "catalog unavailable", "refusal", "wrong group", "changed original", "changed replacement", "cancel before deletion", "delete failed", "cancel during deletion", "start failed", "uncordon failed", "changed after start"} {
		run := func(t *testing.T) {
			old := testFlyLaunchMachine("old")
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "worker"
			old.Region, old.Version = "xyz", "v1"
			md := testMachineDeploymentForSetMachines(t, "immediate", []*fly.Machine{old}, nil)
			md.img, md.appConfig.PrimaryRegion = "example", "xyz"
			md.releaseId = "attempt"
			md.appConfig.HTTPService = nil
			md.waitTimeout, md.leaseTimeout = time.Minute, time.Minute
			client := md.flapsClient.(*mock.FlapsClient)
			ctx, cancel := context.WithCancel(flapsutil.NewContextWithClient(withQuietIOStreams(t.Context()), client))
			defer cancel()
			var calls []string
			fail := errors.New("failed")
			refusal := &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: errors.New("Region xyz is deprecated and cannot have new resources provisioned. Please consider using an alternate region such as iad")}
			client.GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) {
				if kind == "catalog unavailable" {
					return nil, fail
				}

				return deprecatedRegions, nil
			}
			client.GetVolumesFunc = func(context.Context, string) ([]fly.Volume, error) { return nil, nil }
			var staged *fly.Machine
			client.LaunchFunc = func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
				calls = append(calls, "launch")
				require.True(t, in.SkipLaunch && in.SkipServiceRegistration)
				require.Equal(t, "xyz", in.Region)
				require.Equal(t, "app", in.Config.ProcessGroup())
				require.NotEmpty(t, in.Config.Metadata[deployUpdateIDMetadataKey])
				require.Equal(t, "old", in.Config.Metadata[stagedGroupKey])
				if kind == "refusal" {
					return nil, refusal
				}
				staged = &fly.Machine{ID: "new", Version: "v2", State: "stopped", Cordoned: true, Region: in.Region, Config: in.Config, LeaseNonce: "new-lease"}
				if kind == "renewal retry" {
					time.Sleep(5 * time.Second)
					staged.CreatedAt = time.Now().UTC().Format(time.RFC3339)
				}
				if kind == "clock drift" {
					// Create just before a host second rolls over.
					staged.CreatedAt = time.Now().Add(990 * time.Millisecond).UTC().Format(time.RFC3339)
				}
				if kind == "replacement clock behind" {
					staged.CreatedAt = time.Now().Add(-26 * time.Second).UTC().Format(time.RFC3339)
				}
				require.False(t, composeReleaseMachine(staged, &uiex.Release{ID: "attempt", Status: "failed"}))
				if kind == "wrong group" {
					staged.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = "other"
				}

				return staged, nil
			}
			client.WaitFunc = func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
				calls = append(calls, "wait:"+id)

				return nil
			}
			grant := func(id, version string) *fly.MachineLease {
				return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: id + "-lease", Version: version, ExpiresAt: time.Now().Add(time.Minute).Unix()}}
			}
			client.AcquireLeaseFunc = func(_ context.Context, _, id string, ttl *int) (*fly.MachineLease, error) {
				require.Equal(t, "old", id)
				if kind == "changed original" {
					return grant(id, "other"), nil
				}

				g := grant(id, old.Version)
				g.Data.ExpiresAt = time.Now().Unix() + int64(*ttl)

				return g, nil
			}
			deleted, started := false, false
			renewals := 0
			client.RefreshLeaseFunc = func(_ context.Context, _, id string, ttl *int, nonce string) (*fly.MachineLease, error) {
				require.Equal(t, "new-lease", nonce)
				if kind == "cancel before deletion" {
					cancel()
				}
				if kind == "changed replacement" || kind == "changed after start" && started {
					return grant(id, "other"), nil
				}

				// The background refresher requests a minute. Only delay the
				// launch renewal and the reply after deleting the original.
				if kind == "renewal retry" && *ttl == 13 {
					renewals++
					return delayedLaunchRenewal(renewals, nonce, "v2", deleted && !started)
				}
				g := grant(id, "v2")
				if kind == "clock drift" {
					// A 20ms gain over the minute crosses another host second.
					offset := 990 * time.Millisecond
					if *ttl == 13 && deleted {
						offset += 20 * time.Millisecond
					}
					g.Data.ExpiresAt = time.Now().Add(offset).Unix() + int64(*ttl)
				}
				if kind == "replacement clock behind" {
					g.Data.ExpiresAt = time.Now().Unix() - 26 + 13
				}

				return g, nil
			}
			client.ReleaseLeaseFunc = func(_ context.Context, _, id, nonce string) error {
				require.Equal(t, id+"-lease", nonce)
				calls = append(calls, "release:"+id)

				return nil
			}
			client.DestroyFunc = func(c context.Context, _ string, in fly.RemoveMachineInput, nonce string) error {
				deadline, ok := c.Deadline()
				require.True(t, ok && time.Until(deadline) > 65*time.Second)
				if kind == "clock drift" {
					time.Sleep(time.Minute - 5*time.Millisecond)
				}
				deleted = true
				calls = append(calls, "delete:"+in.ID)
				require.Equal(t, "old-lease", nonce)
				if kind == "cancel during deletion" {
					cancel()
				}
				if kind == "delete failed" {
					return fail
				}

				return nil
			}
			client.StartFunc = func(c context.Context, _, id, nonce string) (*fly.MachineStartResponse, error) {
				started = true
				calls = append(calls, "start:"+id)
				require.NoError(t, c.Err())
				require.Equal(t, "new-lease", nonce)
				if kind == "start failed" {
					return nil, fail
				}

				return &fly.MachineStartResponse{}, nil
			}
			client.UncordonFunc = func(c context.Context, _, id, nonce string) error {
				calls = append(calls, "uncordon:"+id)
				require.NoError(t, c.Err())
				require.Equal(t, "new-lease", nonce)
				if kind == "uncordon failed" {
					return fail
				}

				return nil
			}
			client.DeleteMetadataFunc = func(_ context.Context, _, id, key string) error {
				require.Equal(t, "new", id)
				require.Equal(t, stagedGroupKey, key)
				delete(staged.Config.Metadata, key)

				return nil
			}
			require.NoError(t, md.setMachinesForDeployment(ctx))
			require.NoError(t, md.checkPrimaryRegion(ctx))
			err := md.deployMachinesApp(ctx)
			if kind == "renewal retry" {
				require.NoError(t, err)
				require.Equal(t, 5, renewals)
			}
			switch kind {
			case "refusal":
				require.ErrorIs(t, err, refusal)
				require.Contains(t, flyerr.GetErrorSuggestion(err), "--primary-region")
				require.Equal(t, []string{"launch"}, calls)
				return
			case "wrong group":
				require.Equal(t, []string{"launch", "release:new"}, calls)
			case "changed original", "changed replacement", "cancel before deletion":
				require.Equal(t, []string{"launch", "wait:new", "release:old", "release:new"}, calls)
			case "delete failed":
				require.Equal(t, []string{"launch", "wait:new", "delete:old", "release:old", "release:new"}, calls)
			case "start failed", "changed after start":
				require.Equal(t, []string{"launch", "wait:new", "delete:old", "start:new", "release:new"}, calls)
			default:
				require.Equal(t, []string{"launch", "wait:new", "delete:old", "start:new", "uncordon:new", "release:new"}, calls)
				if kind != "uncordon failed" {
					require.Empty(t, staged.GetMetadataByKey(stagedGroupKey))
					if kind != "cancel during deletion" {
						require.NoError(t, err)
					}
					return
				}
			}
			require.ErrorContains(t, err, "staged to replace old")
			remaining := []*fly.Machine{old, staged}
			if kind == "start failed" || kind == "uncordon failed" || kind == "changed after start" {
				remaining = []*fly.Machine{staged}
			}
			retry := testMachineDeploymentForSetMachines(t, "immediate", remaining, nil)
			require.NoError(t, retry.setMachinesForDeployment(t.Context()))
			retryErr := retry.checkPrimaryRegion(t.Context())
			require.ErrorContains(t, retryErr, "staged to replace old")
			require.Contains(t, flyerr.GetErrorSuggestion(retryErr), "Another replacement may already be running")
		}
		t.Run(kind, func(t *testing.T) {
			if kind == "renewal retry" || kind == "clock drift" {
				// Initialize the state waiter's process signal listener outside synctest.
				defer ctrlc.Hook(func() {}).Done()
				synctest.Test(t, run)
				return
			}
			run(t)
		})
	}
}
