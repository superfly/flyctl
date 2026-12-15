package deploy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestImmediateStoppedUpdateTimeout(t *testing.T) {
	for _, tc := range []string{"promoted", "not promoted", "wrong release", "failed", "lost lease", "version changed", "denied", "cancelled", "lease cancelled", "batch", "reused release", "prior transient"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ios, _, _, _ := iostreams.Test()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				old := &fly.Machine{ID: "m", Version: "before", State: "stopped", HostStatus: fly.HostStatusOk, LeaseNonce: "ours", Config: &fly.MachineConfig{Image: "old"}}
				input := &fly.LaunchMachineInput{ID: old.ID, SkipLaunch: true, Config: &fly.MachineConfig{Image: "new", Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: "release"}}}
				start, writes, reads := time.Now(), 0, 0
				client := &mock.FlapsClient{
					UpdateFunc: func(_ context.Context, app string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
						require.Equal(t, "app", app)
						require.Equal(t, old.ID, in.ID)
						require.Equal(t, "ours", nonce)
						writes++
						if tc == "prior transient" {
							if writes == 1 {
								return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusServiceUnavailable, OriginalError: errors.New("unavailable")}
							}

							return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("request timeout")}
						}
						if writes > 1 {
							return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("machine is replacing: concurrent update in progress")}
						}

						return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout, OriginalError: errors.New("request timeout")}
					},
					GetFunc: func(_ context.Context, app, id string) (*fly.Machine, error) {
						require.Equal(t, "app", app)
						require.Equal(t, old.ID, id)
						reads++
						if tc == "denied" {
							return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusForbidden, OriginalError: errors.New("forbidden")}
						}
						if tc == "cancelled" {
							cancel()

							return nil, ctx.Err()
						}
						m := *old
						switch {
						case time.Since(start) < 13*time.Second:
						case time.Since(start) < 18*time.Second || tc == "not promoted":
							m.State = "replacing"
						default:
							m.Version, m.Config = "accepted", input.Config
							if tc == "wrong release" {
								m.Config = &fly.MachineConfig{Image: input.Config.Image, Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: "different"}}
							}
							if tc == "failed" {
								m.State = "failed"
							}
						}

						return &m, nil
					},
					FindLeaseFunc: func(_ context.Context, app, id string) (*fly.MachineLease, error) {
						require.Equal(t, "app", app)
						require.Equal(t, old.ID, id)
						if tc == "lease cancelled" {
							cancel()

							return nil, ctx.Err()
						}
						data := &fly.MachineLeaseData{Nonce: "ours", Version: "accepted"}
						if tc == "lost lease" {
							data.Nonce = "other"
						}
						if tc == "version changed" {
							data.Version = "superseded"
						}

						return &fly.MachineLease{Status: "success", Data: data}, nil
					},
				}
				md := &machineDeployment{strategy: "immediate", app: &flaps.App{Name: "app"}, io: ios, flapsClient: client, waitTimeout: 10 * time.Minute, releaseId: "release"}
				targets := []*fly.Machine{old}
				if tc == "batch" {
					targets = append(targets, &fly.Machine{ID: "second"})
				}
				if tc == "reused release" {
					old.Config.Metadata = input.Config.Metadata
				}
				md.machineSet = machine.NewMachineSet(client, ios, "app", targets, false)
				entry := &machineUpdateEntry{leasableMachine: md.machineSet.GetMachines()[0], launchInput: input}
				err := md.updateMachineInPlace(ctx, entry)
				if tc == "batch" || tc == "reused release" || tc == "prior transient" {
					require.Error(t, err)
					require.Equal(t, 2, writes)
					require.Zero(t, reads)

					return
				}
				switch tc {
				case "promoted":
					require.NoError(t, err)
				case "cancelled", "lease cancelled":
					require.ErrorIs(t, err, context.Canceled)
				default:
					require.ErrorIs(t, err, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout})
				}
				require.Equal(t, 1, writes)
				require.Positive(t, reads)
				require.LessOrEqual(t, time.Since(start), 30*time.Second)
				if tc == "denied" || tc == "cancelled" {
					require.Equal(t, 1, reads)
				}
			})
		})
	}
}

// Exercise the actual fly-go transport. It can retry POSTs below the
// application retry loop, making a second write look like the first.
func TestStoppedUpdateDoesNotConfirmAfterSDKReplay(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	synctest.Test(t, func(t *testing.T) {
		ios, _, _, _ := iostreams.Test()
		ctx := iostreams.NewContext(t.Context(), ios)
		writes, reads := 0, 0
		client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
			Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost {
					reads++

					return machineResponse(req, "{}"), nil
				}
				writes++
				resp := machineResponse(req, `{"error":"unavailable"}`)
				resp.StatusCode = http.StatusRequestTimeout
				if writes == 1 {
					resp.StatusCode = http.StatusServiceUnavailable
				}

				return resp, nil
			}),
		})
		require.NoError(t, err)
		old := &fly.Machine{ID: "m", Version: "before", State: "stopped", LeaseNonce: "ours", Config: &fly.MachineConfig{}}
		md := &machineDeployment{strategy: "immediate", app: &flaps.App{Name: "app"}, io: ios, flapsClient: client, waitTimeout: time.Minute, releaseId: "release"}
		md.machineSet = machine.NewMachineSet(client, ios, "app", []*fly.Machine{old}, false)
		entry := &machineUpdateEntry{
			leasableMachine: md.machineSet.GetMachines()[0],
			launchInput: &fly.LaunchMachineInput{ID: old.ID, SkipLaunch: true, Config: &fly.MachineConfig{
				Image: "new", Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: md.releaseId},
			}},
		}
		err = md.updateMachineInPlace(ctx, entry)
		require.ErrorIs(t, err, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout})
		require.Equal(t, 2, writes)
		require.Zero(t, reads, "the first POST may also have committed")
	})
}
