package imgsrc

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/uiex"
	"go.uber.org/mock/gomock"
)

//go:generate go run go.uber.org/mock/mockgen -package imgsrc -destination flaps_mock_test.go github.com/superfly/flyctl/internal/flapsutil FlapsClient

func testingContext(t *testing.T) context.Context {
	ctx := context.Background()
	ctx = state.WithConfigDirectory(ctx, t.TempDir())

	return ctx
}

func expectMissingReplacementCandidates(client *MockFlapsClient, staleName string, start int, missing error) {
	for i := start; i < replacementNameCandidates; i++ {
		client.EXPECT().GetApp(gomock.Any(), replacementBuilderName(staleName, i)).Return(nil, missing)
	}
}

func TestGetRemoteBuilderAppReplacesMissingPendingApp(t *testing.T) {
	p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
	ctx := testingContext(t)
	client := NewMockFlapsClient(gomock.NewController(t))
	ctx = flapsutil.NewContextWithClient(ctx, client)
	stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
	listing := []flaps.App{stale}
	req := flaps.ListAppsRequest{OrgSlug: "bigorg", AppRole: appRoleRemoteBuilder}
	client.EXPECT().ListApps(gomock.Any(), req).DoAndReturn(func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
		return listing, nil
	}).AnyTimes()
	missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
	var replacement string
	var replacementApp *flaps.App
	client.EXPECT().GetApp(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, name string) (*flaps.App, error) {
		if replacementApp != nil && name == replacement {
			return replacementApp, nil
		}

		return nil, missing
	}).AnyTimes()
	conflict := &flaps.FlapsError{ResponseStatusCode: 422, OriginalError: errors.New("Name has already been taken")}
	client.EXPECT().CreateApp(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
		replacement = req.Name
		require.Equal(t, replacement, req.Name)
		require.NotEqual(t, stale.Name, replacement)
		require.Equal(t, appRoleRemoteBuilder, req.AppRoleID)
		replacementApp = &flaps.App{Name: replacement, Status: "deployed", AppRole: appRoleRemoteBuilder, MachineCount: 1, VolumeCount: 1}

		return nil, conflict
	})
	client.EXPECT().WaitForApp(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, name string) error {
		require.Equal(t, replacement, name)

		return nil
	})
	client.EXPECT().GetVolumes(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, name string) ([]fly.Volume, error) {
		require.Equal(t, replacement, name)

		return []fly.Volume{{ID: "vol"}}, nil
	})
	client.EXPECT().List(gomock.Any(), gomock.Any(), "").DoAndReturn(func(_ context.Context, name, _ string) ([]*fly.Machine, error) {
		require.Equal(t, replacement, name)

		return []*fly.Machine{{ID: "machine", State: "started"}}, nil
	})
	app, err := p.GetRemoteBuilderApp(ctx)
	require.NoError(t, err)
	require.Equal(t, replacement, app.Name)
}

func TestGetRemoteBuilderAppPreservesReplacementName(t *testing.T) {
	p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
	client := NewMockFlapsClient(gomock.NewController(t))
	ctx := flapsutil.NewContextWithClient(testingContext(t), client)
	stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
	req := flaps.ListAppsRequest{OrgSlug: "bigorg", AppRole: appRoleRemoteBuilder}
	client.EXPECT().ListApps(gomock.Any(), req).Return([]flaps.App{stale}, nil)
	missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
	replacement := replacementBuilderName(stale.Name, 0)
	client.EXPECT().GetApp(gomock.Any(), stale.Name).Return(nil, missing)
	client.EXPECT().GetApp(gomock.Any(), replacement).Return(nil, missing)
	expectMissingReplacementCandidates(client, stale.Name, 1, missing)
	reachedCreate := errors.New("reached deterministic CreateApp")
	client.EXPECT().CreateApp(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
		require.Equal(t, replacement, req.Name)

		return nil, reachedCreate
	})

	_, err := p.GetRemoteBuilderApp(ctx)
	require.ErrorIs(t, err, reachedCreate)
}

func TestFindRemoteBuilderSkipsReplacementNameOwnedByAnotherRole(t *testing.T) {
	p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
	client := NewMockFlapsClient(gomock.NewController(t))
	ctx := flapsutil.NewContextWithClient(testingContext(t), client)
	stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
	client.EXPECT().ListApps(gomock.Any(), flaps.ListAppsRequest{
		OrgSlug: "bigorg",
		AppRole: appRoleRemoteBuilder,
	}).Return([]flaps.App{stale}, nil)
	missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
	firstCandidate := replacementBuilderName(stale.Name, 0)
	secondCandidate := replacementBuilderName(stale.Name, 1)
	client.EXPECT().GetApp(gomock.Any(), stale.Name).Return(nil, missing)
	client.EXPECT().GetApp(gomock.Any(), firstCandidate).Return(&flaps.App{
		Name:    firstCandidate,
		AppRole: "ordinary-app",
	}, nil)
	client.EXPECT().GetApp(gomock.Any(), secondCandidate).Return(nil, missing)
	expectMissingReplacementCandidates(client, stale.Name, 2, missing)

	app, replacement, isReplacement, err := p.findRemoteBuilder(ctx)
	require.NoError(t, err)
	require.Nil(t, app)
	require.Equal(t, secondCandidate, replacement)
	require.True(t, isReplacement)
}

func TestFindRemoteBuilderScansPastCandidateGap(t *testing.T) {
	p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
	client := NewMockFlapsClient(gomock.NewController(t))
	ctx := flapsutil.NewContextWithClient(testingContext(t), client)
	stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
	missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
	firstCandidate := replacementBuilderName(stale.Name, 0)
	secondCandidate := replacementBuilderName(stale.Name, 1)
	ready := &flaps.App{Name: secondCandidate, AppRole: appRoleRemoteBuilder, MachineCount: 1, VolumeCount: 1}
	client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{stale}, nil)
	client.EXPECT().GetApp(gomock.Any(), stale.Name).Return(nil, missing)
	client.EXPECT().GetApp(gomock.Any(), firstCandidate).Return(nil, missing)
	client.EXPECT().GetApp(gomock.Any(), secondCandidate).Return(ready, nil)
	expectMissingReplacementCandidates(client, stale.Name, 2, missing)

	app, available, isReplacement, err := p.findRemoteBuilder(ctx)
	require.NoError(t, err)
	require.Equal(t, secondCandidate, app.Name)
	require.Equal(t, firstCandidate, available)
	require.True(t, isReplacement)
}

func TestFindRemoteBuilderSkipsForbiddenCandidate(t *testing.T) {
	p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
	client := NewMockFlapsClient(gomock.NewController(t))
	ctx := flapsutil.NewContextWithClient(testingContext(t), client)
	stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
	missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
	forbidden := &flaps.FlapsError{ResponseStatusCode: 403, OriginalError: errors.New("not authorized")}
	client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{stale}, nil)
	client.EXPECT().GetApp(gomock.Any(), stale.Name).Return(nil, missing)
	client.EXPECT().GetApp(gomock.Any(), replacementBuilderName(stale.Name, 0)).Return(nil, forbidden)
	expectMissingReplacementCandidates(client, stale.Name, 1, missing)

	app, available, isReplacement, err := p.findRemoteBuilder(ctx)
	require.NoError(t, err)
	require.Nil(t, app)
	require.Equal(t, replacementBuilderName(stale.Name, 1), available)
	require.True(t, isReplacement)
}

func TestEnsureBuilderPreservesHalfCreatedPendingApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewMockFlapsClient(gomock.NewController(t))
		ctx := flapsutil.NewContextWithClient(testingContext(t), client)
		app := flaps.App{Name: "fly-builder-abandoned", Status: "pending", VolumeCount: 1}
		client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{app}, nil)
		client.EXPECT().GetVolumes(gomock.Any(), app.Name).Return([]fly.Volume{{ID: "vol"}}, nil).AnyTimes()
		client.EXPECT().List(gomock.Any(), app.Name, "").Return(nil, nil).AnyTimes()

		_, _, err := (&Provisioner{useVolume: true}).EnsureBuilder(ctx, "ord", false)
		require.ErrorContains(t, err, "--recreate-builder")
	})
}

func TestEnsureBuilderPreservesPendingApp(t *testing.T) {
	for _, status := range []int{403, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client := NewMockFlapsClient(gomock.NewController(t))
			ctx := flapsutil.NewContextWithClient(testingContext(t), client)
			app := flaps.App{Name: "fly-builder-pending", Status: "pending"}
			client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{app}, nil)
			want := &flaps.FlapsError{ResponseStatusCode: status, OriginalError: errors.New("Could not find App")}
			client.EXPECT().GetApp(gomock.Any(), app.Name).Return(nil, want)
			_, _, err := (&Provisioner{useVolume: true}).EnsureBuilder(ctx, "ord", false)
			require.ErrorIs(t, err, want)
		})
	}
}

func TestEnsureBuilderWaitsForPendingApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewMockFlapsClient(gomock.NewController(t))
		ctx := flapsutil.NewContextWithClient(testingContext(t), client)
		app := flaps.App{Name: "fly-builder-pending", Status: "pending"}
		client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{app}, nil)
		client.EXPECT().GetApp(gomock.Any(), app.Name).Return(&app, nil)
		volumeChecks := 0
		client.EXPECT().GetVolumes(gomock.Any(), app.Name).DoAndReturn(func(context.Context, string) ([]fly.Volume, error) {
			volumeChecks++
			if volumeChecks < 3 {
				return nil, nil
			}

			return []fly.Volume{{ID: "vol"}}, nil
		}).AnyTimes()
		client.EXPECT().List(gomock.Any(), app.Name, "").Return([]*fly.Machine{{ID: "machine", State: "started"}}, nil)

		machine, builderApp, err := (&Provisioner{useVolume: true}).EnsureBuilder(ctx, "ord", false)
		require.NoError(t, err)
		require.Equal(t, "machine", machine.ID)
		require.Equal(t, app.Name, builderApp.Name)
	})
}

func TestEnsureBuilderWaitsForDeployedReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
		client := NewMockFlapsClient(gomock.NewController(t))
		ctx := flapsutil.NewContextWithClient(testingContext(t), client)
		stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
		replacement := flaps.App{
			Name:    replacementBuilderName(stale.Name, 0),
			Status:  "deployed",
			AppRole: appRoleRemoteBuilder,
		}
		client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{stale}, nil)
		missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
		client.EXPECT().GetApp(gomock.Any(), stale.Name).Return(nil, missing)
		client.EXPECT().GetApp(gomock.Any(), replacement.Name).Return(&replacement, nil)
		client.EXPECT().GetApp(gomock.Any(), replacementBuilderName(stale.Name, 1)).Return(nil, missing)
		expectMissingReplacementCandidates(client, stale.Name, 2, missing)
		volumeChecks := 0
		client.EXPECT().GetVolumes(gomock.Any(), replacement.Name).DoAndReturn(func(context.Context, string) ([]fly.Volume, error) {
			volumeChecks++
			if volumeChecks < 3 {
				return nil, nil
			}

			return []fly.Volume{{ID: "vol"}}, nil
		}).AnyTimes()
		client.EXPECT().List(gomock.Any(), replacement.Name, "").Return([]*fly.Machine{{ID: "machine", State: "started"}}, nil)

		machine, builderApp, err := p.EnsureBuilder(ctx, "ord", false)
		require.NoError(t, err)
		require.Equal(t, "machine", machine.ID)
		require.Equal(t, replacement.Name, builderApp.Name)
	})
}

func TestEnsureBuilderDoesNotDeleteIncompleteReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
		client := NewMockFlapsClient(gomock.NewController(t))
		ctx := flapsutil.NewContextWithClient(testingContext(t), client)
		stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
		firstName := replacementBuilderName(stale.Name, 0)
		replacement := flaps.App{Name: firstName, Status: "deployed", AppRole: appRoleRemoteBuilder}
		client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{stale}, nil)
		missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
		client.EXPECT().GetApp(gomock.Any(), stale.Name).Return(nil, missing)
		client.EXPECT().GetApp(gomock.Any(), firstName).Return(&replacement, nil)
		expectMissingReplacementCandidates(client, stale.Name, 1, missing)
		client.EXPECT().GetVolumes(gomock.Any(), firstName).Return(nil, nil).AnyTimes()

		_, _, err := p.EnsureBuilder(ctx, "ord", false)
		require.ErrorContains(t, err, "--recreate-builder")
	})
}

func TestEnsureBuilderDoesNotDeleteIncompleteCreateWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7})
		client := NewMockFlapsClient(gomock.NewController(t))
		ctx := flapsutil.NewContextWithClient(testingContext(t), client)
		stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
		replacementName := replacementBuilderName(stale.Name, 0)
		client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{stale}, nil)
		missing := &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
		client.EXPECT().GetApp(gomock.Any(), stale.Name).Return(nil, missing)
		client.EXPECT().GetApp(gomock.Any(), replacementName).Return(nil, missing)
		expectMissingReplacementCandidates(client, stale.Name, 1, missing)
		conflict := &flaps.FlapsError{ResponseStatusCode: 422, OriginalError: errors.New("Name has already been taken")}
		client.EXPECT().CreateApp(gomock.Any(), gomock.Any()).Return(nil, conflict)
		client.EXPECT().WaitForApp(gomock.Any(), replacementName).Return(nil)
		winner := flaps.App{Name: replacementName, Status: "deployed", AppRole: appRoleRemoteBuilder}
		client.EXPECT().GetApp(gomock.Any(), replacementName).Return(&winner, nil)
		client.EXPECT().GetVolumes(gomock.Any(), replacementName).Return(nil, nil).AnyTimes()

		_, _, err := p.EnsureBuilder(ctx, "ord", false)
		require.ErrorContains(t, err, "is still provisioning")
	})
}

func TestEnsureBuilderPreservesEmptyPendingApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := NewMockFlapsClient(gomock.NewController(t))
		ctx := flapsutil.NewContextWithClient(testingContext(t), client)
		app := flaps.App{Name: "fly-builder-abandoned", Status: "pending"}
		client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{app}, nil)
		client.EXPECT().GetApp(gomock.Any(), app.Name).Return(&app, nil)
		client.EXPECT().GetVolumes(gomock.Any(), app.Name).Return(nil, nil).AnyTimes()

		_, _, err := (&Provisioner{useVolume: true}).EnsureBuilder(ctx, "ord", false)
		require.ErrorContains(t, err, "--recreate-builder")
	})
}

func TestEnsureBuilderRecreatesPendingAppOnRequest(t *testing.T) {
	client := NewMockFlapsClient(gomock.NewController(t))
	ctx := flapsutil.NewContextWithClient(testingContext(t), client)
	app := flaps.App{Name: "fly-builder-abandoned", Status: "pending"}
	client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{app}, nil)
	client.EXPECT().GetApp(gomock.Any(), app.Name).Return(&app, nil)
	reachedDelete := errors.New("reached requested DeleteApp")
	client.EXPECT().DeleteApp(gomock.Any(), app.Name).Return(reachedDelete)

	_, _, err := (&Provisioner{useVolume: true}).EnsureBuilder(ctx, "ord", true)
	require.ErrorIs(t, err, reachedDelete)
}

func TestEnsureBuilderPendingWaitHonorsCancellation(t *testing.T) {
	client := NewMockFlapsClient(gomock.NewController(t))
	ctx, cancel := context.WithCancel(flapsutil.NewContextWithClient(testingContext(t), client))
	app := flaps.App{Name: "fly-builder-pending", Status: "pending"}
	client.EXPECT().ListApps(gomock.Any(), gomock.Any()).Return([]flaps.App{app}, nil)
	client.EXPECT().GetApp(gomock.Any(), app.Name).Return(&app, nil)
	client.EXPECT().GetVolumes(gomock.Any(), app.Name).DoAndReturn(func(context.Context, string) ([]fly.Volume, error) {
		cancel()

		return nil, nil
	})

	_, _, err := (&Provisioner{useVolume: true}).EnsureBuilder(ctx, "ord", false)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCreateBuilderCleanupSurvivesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(testingContext(t))
	appDeleted := false
	volumeDeleted := false
	client := &mock.FlapsClient{
		CreateAppFunc: func(context.Context, flaps.CreateAppRequest) (*flaps.App, error) {
			return &flaps.App{Name: "builder"}, nil
		},
		AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
			return &flaps.AssignIPResponse{}, nil
		},
		WaitForAppFunc: func(context.Context, string) error { return nil },
		CreateVolumeFunc: func(context.Context, string, fly.CreateVolumeRequest) (*fly.Volume, error) {
			return &fly.Volume{ID: "volume", Region: "ord"}, nil
		},
		LaunchFunc: func(ctx context.Context, _ string, _ fly.LaunchMachineInput) (*fly.Machine, error) {
			cancel()

			return nil, ctx.Err()
		},
		DeleteVolumeFunc: func(ctx context.Context, appName, volumeID string) (*fly.Volume, error) {
			require.NoError(t, ctx.Err())
			require.Equal(t, "builder", appName)
			require.Equal(t, "volume", volumeID)
			volumeDeleted = true

			return nil, nil
		},
		DeleteAppFunc: func(ctx context.Context, name string) error {
			require.NoError(t, ctx.Err())
			require.Equal(t, "builder", name)
			appDeleted = true

			return nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, client)

	_, _, err := NewProvisionerUiexOrg(&uiex.Organization{Slug: "bigorg", InternalNumericID: 7}).createBuilder(ctx, "ord", "builder")
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, volumeDeleted)
	require.True(t, appDeleted)
}

func TestValidateBuilder(t *testing.T) {
	ctx := testingContext(t)
	p := NewProvisionerUiexOrg(&uiex.Organization{})

	hasVolumes := false
	hasMachines := false
	flapsClient := mock.FlapsClient{
		GetVolumesFunc: func(ctx context.Context, appName string) ([]fly.Volume, error) {
			if hasVolumes {
				return []fly.Volume{{
					ID: "bigvolume",
				}}, nil
			} else {
				return []fly.Volume{}, nil
			}
		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			if hasMachines {
				return []*fly.Machine{{
					ID:    "bigmachine",
					State: "started",
				}}, nil
			} else {
				return []*fly.Machine{}, nil
			}
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)

	_, err := p.validateBuilder(ctx, nil)
	assert.EqualError(t, err, NoBuilderApp.Error())

	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.EqualError(t, err, NoBuilderVolume.Error())

	hasVolumes = true
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.EqualError(t, err, InvalidMachineCount.Error())

	hasMachines = true
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.NoError(t, err)
}

func TestValidateBuilderAPIErrors(t *testing.T) {
	synctest.Test(t, testValidateBuilderAPIErrors)
}

func testValidateBuilderAPIErrors(t *testing.T) {
	ctx := testingContext(t)
	p := NewProvisionerUiexOrg(&uiex.Organization{})

	maxVolumeRetries := 3
	volumeRetries := 0
	volumesShouldFail := false

	maxMachineRetries := 3
	machineRetries := 0
	machinesShouldFail := false

	responseStatusCode := 500

	flapsClient := mock.FlapsClient{
		GetVolumesFunc: func(ctx context.Context, appName string) ([]fly.Volume, error) {
			if volumesShouldFail {
				volumeRetries += 1

				if volumeRetries < maxVolumeRetries {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: responseStatusCode,
						ResponseBody:       []byte("internal server error"),
					}
				}
			}

			return []fly.Volume{{
				ID: "bigvolume",
			}}, nil

		},
		ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
			if machinesShouldFail {
				machineRetries += 1

				if machineRetries < maxMachineRetries {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: responseStatusCode,
						ResponseBody:       []byte("internal server error"),
					}
				}
			}

			return []*fly.Machine{{
				ID:    "bigmachine",
				State: "started",
			}}, nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)

	volumesShouldFail = true
	_, err := p.validateBuilder(ctx, &flaps.App{})
	assert.NoError(t, err)

	volumeRetries = 0
	maxVolumeRetries = 7
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.Error(t, err)

	volumeRetries = 0
	responseStatusCode = 404
	// we should only try once if the error is not a server error
	_, err = p.validateBuilder(ctx, &flaps.App{})
	var flapsErr *flaps.FlapsError
	assert.True(t, errors.As(err, &flapsErr))
	assert.Equal(t, 404, flapsErr.ResponseStatusCode)
	assert.Equal(t, 1, volumeRetries)

	volumesShouldFail = false
	machinesShouldFail = true
	responseStatusCode = 500
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.NoError(t, err)

	machineRetries = 0
	maxMachineRetries = 7
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.Error(t, err)

	machineRetries = 0
	responseStatusCode = 404
	// we should only try once if the error is not a server error
	_, err = p.validateBuilder(ctx, &flaps.App{})
	assert.True(t, errors.As(err, &flapsErr))
	assert.Equal(t, 404, flapsErr.ResponseStatusCode)
	assert.Equal(t, 1, machineRetries)
}

func TestValidateBuilderNotStarted(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	client := NewMockFlapsClient(ctrl)

	ctx := testingContext(t)
	ctx = flapsutil.NewContextWithClient(ctx, client)

	provisioner := NewProvisionerUiexOrg(&uiex.Organization{})
	provisioner.useVolume = false

	client.EXPECT().List(gomock.Any(), gomock.Eq(""), gomock.Any()).Return([]*fly.Machine{
		{State: "stopped"},
	}, nil)
	machine, err := provisioner.validateBuilder(ctx, &flaps.App{})
	assert.ErrorIs(t, err, BuilderMachineNotStarted)
	assert.NotNil(t, machine, "Go functions usually return either a value or an error, but this is not")
}

func TestValidateBuilderKind(t *testing.T) {
	buildkitMachine := &fly.Machine{ID: "buildkit", State: "started", Config: &fly.MachineConfig{
		Services: []fly.MachineService{{InternalPort: buildkitGRPCPort}},
	}}
	classicMachine := &fly.Machine{ID: "classic", State: "started", Config: &fly.MachineConfig{
		Services: []fly.MachineService{{InternalPort: 8080}},
	}}

	stopped := func(m *fly.Machine) *fly.Machine {
		c := *m
		c.State = "stopped"
		return &c
	}

	tests := []struct {
		name        string
		provisioner *Provisioner
		machine     *fly.Machine
		wantReplace bool
	}{
		{"classic build reuses classic builder", NewProvisionerUiexOrg(&uiex.Organization{}), classicMachine, false},
		{"classic build replaces buildkit builder", NewProvisionerUiexOrg(&uiex.Organization{}), buildkitMachine, true},
		{"buildkit build reuses buildkit builder", NewBuildkitProvisioner(&uiex.Organization{}, "", DefaultBuildkitImage), buildkitMachine, false},
		{"buildkit build replaces classic builder", NewBuildkitProvisioner(&uiex.Organization{}, "", DefaultBuildkitImage), classicMachine, true},
		{"classic build replaces stopped buildkit builder", NewProvisionerUiexOrg(&uiex.Organization{}), stopped(buildkitMachine), true},
		{"buildkit build replaces stopped classic builder", NewBuildkitProvisioner(&uiex.Organization{}, "", DefaultBuildkitImage), stopped(classicMachine), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testingContext(t)
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetVolumesFunc: func(ctx context.Context, appName string) ([]fly.Volume, error) {
					return []fly.Volume{{ID: "vol"}}, nil
				},
				ListFunc: func(ctx context.Context, appName, state string) ([]*fly.Machine, error) {
					return []*fly.Machine{tt.machine}, nil
				},
			})

			machine, err := tt.provisioner.validateBuilder(ctx, &flaps.App{})
			if tt.wantReplace {
				assert.ErrorIs(t, err, ShouldReplaceBuilderMachine)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.machine.ID, machine.ID)
			}
		})
	}
}

func TestCreateBuilder(t *testing.T) {
	synctest.Test(t, testCreateBuilder)
}

func testCreateBuilder(t *testing.T) {
	ctx := testingContext(t)
	assertOrg := authtest.Organization(t, 7)
	org := &uiex.Organization{
		Slug: "bigorg", InternalNumericID: 7,
	}
	p := NewProvisionerUiexOrg(org)

	createAppShouldFail := false
	allocateIPAddressShouldFail := false
	apiClient := mock.Client{}

	waitForAppShouldFail := false
	launchShouldFail := false
	var launched *fly.MachineConfig
	var volumeGuest *fly.MachineGuest

	createVolumeShouldFail := false
	maxCreateVolumeAttempts := 3
	createVolumeAttempts := 0

	flapsClient := mock.FlapsClient{
		CreateAppFunc: func(ctx context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
			assertOrg(ctx)
			if createAppShouldFail {
				return nil, errors.New("create app failed")
			}

			return &flaps.App{
				Name: req.Name,
			}, nil
		},
		AssignIPFunc: func(ctx context.Context, appName string, req flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
			assertOrg(ctx)
			if allocateIPAddressShouldFail {
				return nil, errors.New("allocate ip address failed")
			}

			return &flaps.AssignIPResponse{}, nil
		},
		WaitForAppFunc: func(ctx context.Context, name string) error {
			if waitForAppShouldFail {
				return errors.New("wait for app failed")
			}

			return nil
		},
		CreateVolumeFunc: func(ctx context.Context, appName string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
			assertOrg(ctx)
			volumeGuest = req.ComputeRequirements
			if createVolumeShouldFail {
				createVolumeAttempts += 1

				if createVolumeAttempts < maxCreateVolumeAttempts {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: 500,
						ResponseBody:       []byte("internal server error"),
					}
				}
			}

			return &fly.Volume{
				ID: "bigvolume",
			}, nil
		},
		DeleteVolumeFunc: func(ctx context.Context, appName, volumeId string) (*fly.Volume, error) {
			return nil, nil
		},
		LaunchFunc: func(ctx context.Context, appName string, input fly.LaunchMachineInput) (*fly.Machine, error) {
			assertOrg(ctx)
			launched = input.Config
			if launchShouldFail {
				return nil, errors.New("launch machine failed")
			}

			return &fly.Machine{
				ID:    "bigmachine",
				State: "started",
			}, nil
		},
		WaitFunc: func(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
			time.Sleep(1 * time.Second)

			return nil
		},
	}
	ctx = flyutil.NewContextWithClient(ctx, &apiClient)
	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)

	stale := flaps.App{Name: "fly-builder-stale", Status: "pending", AppRole: appRoleRemoteBuilder}
	flapsClient.GetVolumesFunc = func(_ context.Context, name string) ([]fly.Volume, error) {
		require.Equal(t, stale.Name, name)
		return nil, &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("Could not find App")}
	}
	flapsClient.ListAppsFunc = func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
		return []flaps.App{stale}, nil
	}
	flapsClient.GetAppFunc = func(_ context.Context, _ string) (*flaps.App, error) {
		return nil, flaps.ErrFlapsNotFound
	}
	machine, app, err := p.EnsureBuilder(ctx, "ord", false)
	require.NoError(t, err)
	assert.Equal(t, "bigmachine", machine.ID)
	assert.NotEqual(t, stale.Name, app.Name)
	require.Len(t, launched.Services, 1)
	service := launched.Services[0]
	require.Equal(t, 8080, service.InternalPort)
	require.Len(t, service.Ports, 2)
	assert.Equal(t, 80, *service.Ports[0].Port)
	assert.Equal(t, []string{"http"}, service.Ports[0].Handlers)
	assert.True(t, service.Ports[0].ForceHTTPS)
	assert.Equal(t, 443, *service.Ports[1].Port)
	assert.Equal(t, []string{"tls"}, service.Ports[1].Handlers)
	require.NotNil(t, service.Ports[1].TLSOptions)
	assert.Equal(t, []string{"http/1.1"}, service.Ports[1].TLSOptions.ALPN)
	assert.Nil(t, service.Ports[1].HTTPOptions)

	for _, tc := range []struct {
		name                  string
		trial, paid, buildkit bool
		cpus, memory          int
	}{
		{"trial classic", true, true, false, 4, 4096},
		{"trial buildkit", true, false, true, 2, 4096},
		{"trial buildkit on paid plan", true, true, true, 2, 4096},
		{"paid buildkit", false, true, true, 8, 8192},
		{"unpaid buildkit", false, false, true, 4, 4096},
	} {
		builderOrg := *org
		builderOrg.PaidPlan = tc.paid
		if tc.trial {
			builderOrg.BillingStatus = uiex.BillingStatusTrialActive
		}
		provisioner := NewProvisionerUiexOrg(&builderOrg)
		if tc.buildkit {
			provisioner = NewBuildkitProvisioner(&builderOrg, "", DefaultBuildkitImage)
		}
		_, _, err := provisioner.createBuilder(ctx, "ord", "builder")
		require.NoError(t, err)
		want := &fly.MachineGuest{CPUKind: "shared", CPUs: tc.cpus, MemoryMB: tc.memory}
		assert.Equal(t, want, volumeGuest, tc.name)
		assert.Equal(t, want, launched.Guest, tc.name)
	}

	p.buildkitImage = DefaultBuildkitImage
	_, _, err = p.createBuilder(ctx, "ord", "builder")
	require.NoError(t, err)
	require.Len(t, launched.Services, 1)
	assert.Equal(t, 1234, launched.Services[0].InternalPort)
	assert.Empty(t, launched.Services[0].Ports[0].Handlers)
	p.buildkitImage = ""

	createAppShouldFail = true
	_, _, err = p.createBuilder(ctx, "ord", "builder")
	assert.Error(t, err)

	createAppShouldFail = false
	allocateIPAddressShouldFail = true
	_, _, err = p.createBuilder(ctx, "ord", "builder")
	assert.Error(t, err)

	allocateIPAddressShouldFail = false
	waitForAppShouldFail = true
	_, _, err = p.createBuilder(ctx, "ord", "builder")
	assert.Error(t, err)

	waitForAppShouldFail = false
	createVolumeShouldFail = true
	_, _, err = p.createBuilder(ctx, "ord", "builder")
	assert.NoError(t, err)

	createVolumeAttempts = 0
	maxCreateVolumeAttempts = 7
	_, _, err = p.createBuilder(ctx, "ord", "builder")
	assert.Error(t, err)

	createVolumeShouldFail = false
	launchShouldFail = true
	_, _, err = p.createBuilder(ctx, "ord", "builder")
	assert.Error(t, err)
}

func TestStartOrRestartBuilderMachine(t *testing.T) {
	t.Parallel()
	ctx := testingContext(t)

	couldNotReserveResources := false
	started := false
	flapsClient := mock.FlapsClient{
		StartFunc: func(ctx context.Context, appName, machineID string, nonce string) (*fly.MachineStartResponse, error) {
			started = true

			return nil, nil
		},
		RestartFunc: func(ctx context.Context, appName string, input fly.RestartMachineInput, nonce string) error {
			if couldNotReserveResources {
				return &flaps.FlapsError{
					OriginalError: fmt.Errorf("failed to restart VM xyzabc: unknown: could not reserve resource for machine: insufficient memory available to fulfill request"),
				}
			}

			return nil
		},
		WaitFunc: func(ctx context.Context, appName string, machineID string, waitOpts ...flaps.WaitOption) (err error) {
			return nil
		},
	}

	ctx = flapsutil.NewContextWithClient(ctx, &flapsClient)
	err := startOrRestartBuilderMachine(ctx, "", &fly.Machine{ID: "bigmachine"})
	assert.NoError(t, err)
	err = startOrRestartBuilderMachine(ctx, "", &fly.Machine{ID: "bigmachine", State: "stopped"})
	assert.NoError(t, err)
	assert.True(t, started)

	couldNotReserveResources = true
	err = startOrRestartBuilderMachine(ctx, "", &fly.Machine{ID: "bigmachine"})
	assert.Error(t, err)
	assert.ErrorIs(t, err, ShouldReplaceBuilderMachine)
}
