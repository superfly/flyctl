package imgsrc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

func TestEnsureBuilderDuringProvisioning(t *testing.T) {
	for _, stage := range []string{"before volume", "before Machine"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resume := make(chan struct{})
				var mu sync.Mutex
				var apps []flaps.App
				var volumes []fly.Volume
				var machines []*fly.Machine
				var observed string
				var waits int
				ctx := flapsutil.NewContextWithClient(testingContext(t), &mock.FlapsClient{
					ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
						return apps, nil
					},
					CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
						apps = append(apps, flaps.App{Name: req.Name, ID: "app-id"})
						return &apps[0], nil
					},
					AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
						return &flaps.AssignIPResponse{}, nil
					},
					WaitForAppFunc: func(context.Context, string) error {
						if stage == "before volume" {
							<-resume
						}
						return nil
					},
					CreateVolumeFunc: func(context.Context, string, fly.CreateVolumeRequest) (*fly.Volume, error) {
						mu.Lock()
						defer mu.Unlock()
						volumes = append(volumes, fly.Volume{ID: "volume", Region: "iad"})
						return &volumes[0], nil
					},
					LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
						if stage == "before Machine" {
							<-resume
						}
						mu.Lock()
						defer mu.Unlock()
						machines = append(machines, &fly.Machine{ID: "machine", State: "starting", Config: in.Config})

						return machines[0], nil
					},
					WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
						mu.Lock()
						defer mu.Unlock()
						waits++
						return nil
					},
					GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
						mu.Lock()
						defer mu.Unlock()
						if len(volumes) == 0 {
							observed = "before volume"
						}

						return volumes, nil
					},
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
						mu.Lock()
						defer mu.Unlock()
						if len(machines) == 0 {
							observed = "before Machine"
						}

						return machines, nil
					},
					DeleteAppFunc: func(context.Context, string) error {
						t.Error("deleted a builder during setup")
						return errors.New("unexpected delete")
					},
				})

				org := &uiex.Organization{Slug: "org", InternalNumericID: 7}
				ensure := func() {
					p := NewBuildkitProvisioner(org, "", DefaultBuildkitImage)
					machine, app, err := p.EnsureBuilder(ctx, "iad", false)
					if err != nil || app == nil || app.Name != apps[0].Name || machine == nil || machine.ID != "machine" {
						t.Errorf("EnsureBuilder returned machine=%v app=%v err=%v", machine, app, err)
					}
				}
				var callers sync.WaitGroup
				callers.Go(ensure)
				synctest.Wait() // The creator is paused in WaitForApp or Launch.
				callers.Go(ensure)
				synctest.Wait() // The second caller has observed the incomplete builder.
				close(resume)
				callers.Wait()
				require.Equal(t, stage, observed)
				require.Equal(t, 2, waits)
				require.Len(t, apps, 1)
				require.Len(t, volumes, 1)
				require.Len(t, machines, 1)
			})
		})
	}
}

func TestEnsureBuilderStopsWaiting(t *testing.T) {
	for _, scenario := range []string{"canceled", "timeout", "same name with a new ID", "incompatible builder", "forbidden"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(testingContext(t))
				defer cancel()
				reads := 0
				denied := &flaps.FlapsError{ResponseStatusCode: 403, OriginalError: errors.New("forbidden")}
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
					ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
						app := flaps.App{ID: "original", Name: "shared-builder"}
						if reads > 0 && scenario == "same name with a new ID" {
							app.ID = "replacement"
						}
						return []flaps.App{app}, nil
					},
					GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
						return []fly.Volume{{ID: "volume"}}, nil
					},
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
						reads++
						if reads == 1 || scenario == "timeout" {
							return nil, nil
						}
						if scenario == "forbidden" {
							return nil, denied
						}

						return []*fly.Machine{{ID: "machine", State: "started"}}, nil
					},
					DeleteAppFunc: func(context.Context, string) error { t.Fatal("deleted shared builder"); return nil },
				})
				p := NewProvisionerUiexOrg(&uiex.Organization{})
				if scenario == "incompatible builder" {
					p.buildkitImage = DefaultBuildkitImage
				}
				if scenario == "canceled" {
					time.AfterFunc(time.Second, cancel)
				}
				recorder := recordBuilderSpans(t)
				ctx, command := tracing.CMDSpan(ctx, "cmd.deploy")
				defer command.End()
				start := time.Now()
				_, _, err := p.EnsureBuilder(ctx, "iad", false)
				require.ErrorIs(t, err, ErrWaitingForBuilder)
				span := builderSpan(t, recorder, "ensure_builder")
				require.Equal(t, codes.Error, span.Status().Code)
				switch scenario {
				case "canceled":
					require.ErrorIs(t, err, context.Canceled)
					require.Equal(t, time.Second, time.Since(start))
					require.Equal(t, 1, reads)
				case "timeout":
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.NoError(t, ctx.Err())
					require.Contains(t, span.Attributes(), attribute.String("failure.context_state", "deadline"))
					require.Contains(t, span.Attributes(), attribute.Bool("failure.deadline_elapsed", true))
					require.Contains(t, span.Attributes(), attribute.String("context.cause.type", "deadline"))
				case "same name with a new ID":
					require.ErrorContains(t, err, "builder changed")
				case "incompatible builder":
					require.ErrorIs(t, err, ShouldReplaceBuilderMachine)
				case "forbidden":
					require.ErrorIs(t, err, denied)
				}
			})
		})
	}
}
