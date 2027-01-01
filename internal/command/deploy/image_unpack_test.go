package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

const unpackDigest = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"

const failedUnpack = `{"id":"unpack","version":"new","instance_id":"new","state":"failed",
	"config":{"image":"example:v2"},"image_ref":{"digest":"` + unpackDigest + `"},
	"events":[{"id":"last","type":"launch","status":"failed","source":"flyd",
	"request":{"Transition":"prepareImage","Error":"image, example:v2, possibly exceeds maximum of 8GiB uncompressed"}}]}`

func TestDeployImageUnpack(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	for _, tc := range []struct {
		name, replace, with string
		stop                bool
	}{
		{"size limit", "", "", true},
		{"unknown limit", "maximum of 8GiB uncompressed", "the host's maximum uncompressed image size", true},
		{"different Machine", "unpack", "another", false},
		{"legacy version", `"version":"new",`, "", true},
		{"wrong legacy version", `"version":"new","instance_id":"new"`, `"instance_id":"old"`, false},
		{"missing instance", `"instance_id":"new",`, "", false},
		{"different version", `"version":"new"`, `"version":"old"`, false},
		{"different instance", `"instance_id":"new"`, `"instance_id":"old"`, false},
		{"different image", "image, example:v2", "image, example:v3", false},
		{"moved tag", unpackDigest, "sha256:def", false},
		{"different config", `"image":"example:v2"`, `"image":"example:v3"`, false},
		{"no events", `"events"`, `"missing"`, false},
		{"older failure", `"events":[`, `"events":[{"type":"start"},`, false},
		{"different source", "flyd", "user", false},
		{"different event", "launch", "start", false},
		{"different state", `"state":"failed"`, `"state":"started"`, false},
		{"wrong transition", "prepareImage", "start", false},
		{"host storage", "possibly exceeds maximum of 8GiB uncompressed", "failed to copy: write /private: no space left on device", false},
		{"untrusted suffix", "uncompressed", "uncompressed /private", false},
		{"malformed", failedUnpack, "{", false},
		{"still replacing", "started", "replacing", false},
		{"unresolved tag", unpackDigest, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			body := strings.Replace(failedUnpack, tc.replace, tc.with, 1)
			current := `{"id":"unpack","version":"old","instance_id":"old","state":"started","host_status":"ok"}`
			if tc.name == "still replacing" {
				current = strings.Replace(current, tc.replace, tc.with, 1)
			}
			var history int
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
				Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, "/v1/apps/app/machines/unpack", req.URL.Path)
					if req.URL.Query().Has("version") {
						history++
						deadline, ok := req.Context().Deadline()
						assert.True(t, ok)
						assert.LessOrEqual(t, time.Until(deadline), 2*time.Second)
						assert.Equal(t, "new", req.URL.Query().Get("version"))

						return machineResponse(req, body), nil
					}

					return machineResponse(req, current), nil
				}),
			})
			require.NoError(t, err)
			md := &machineDeployment{app: &flaps.App{Name: "app"}, flapsClient: client}
			old := &fly.Machine{ID: "unpack", Version: "old"}
			target := &fly.Machine{ID: old.ID, Version: "new", InstanceID: "new", Config: &fly.MachineConfig{Image: "example:v2"}, ImageRef: fly.MachineImageRef{Digest: unpackDigest}}
			wantReads := 1
			if tc.name == "unresolved tag" {
				target.ImageRef.Digest = ""
				wantReads = 0
			}
			if tc.name == "still replacing" {
				wantReads = 0
			}
			waitErr := &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("machine reached terminal state failed")}
			err = md.verifyDeployUpdate(ctx, ctx, old, target, waitErr)
			require.ErrorContains(t, err, "remains on previous version")
			require.Equal(t, wantReads, history)
			var terminal *unrecoverableError
			require.Equal(t, tc.stop, errors.As(err, &terminal))
			require.NotContains(t, err.Error(), "/private")
		})
	}
}

func TestDeployUnpackIgnoresSiblingWaitError(t *testing.T) {
	ctx := t.Context()
	previous := &fly.Machine{ID: "sibling", Version: "old", InstanceID: "old", State: "started", HostStatus: fly.HostStatusOk}
	client := &mock.FlapsClient{
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return previous, nil },
		GetMachineVersionFunc: func(context.Context, string, string, string, any) error {
			t.Error("read history using another Machine's failure")

			return errors.New("unexpected read")
		},
	}
	waitErr := &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("machine reached terminal state failed")}
	_, failure := machine.VerifyUpdateApplied(ctx, client, "app", previous, &fly.Machine{ID: "sibling", Version: "failed"}, waitErr)
	var failed *machine.FailedCandidateError
	require.ErrorAs(t, failure, &failed)

	worker, cancel := context.WithCancelCause(ctx)
	cancel(fmt.Errorf("sibling update: %w", failure))
	md := &machineDeployment{app: &flaps.App{Name: "app"}, flapsClient: client}
	target := &fly.Machine{ID: "unpack", Version: "new", InstanceID: "new", Config: &fly.MachineConfig{Image: "example:v2"}, ImageRef: fly.MachineImageRef{Digest: unpackDigest}}
	// net/http can wrap the group's cancellation cause in a wait error.
	err := md.verifyDeployUpdate(worker, ctx, &fly.Machine{ID: "unpack", Version: "old"}, target, fmt.Errorf("wait: %w", context.Cause(worker)))
	require.ErrorIs(t, err, context.Canceled)
}

func TestDeployUnpackStopsRecovery(t *testing.T) {
	for _, mode := range []string{"separate groups", "same group", "warm and cold", "legacy update", "deploy canceled", "missing history", "wrapped failure"} {
		t.Run(mode, func(t *testing.T) { testDeployUnpackStopsRecovery(t, mode) })
	}
}

func testDeployUnpackStopsRecovery(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(withQuietIOStreams(t.Context()), 5*time.Second)
	defer cancel()
	sameGroup := mode != "separate groups" && mode != "legacy update"
	ready := make(chan struct{})
	var unpackCtx context.Context
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	var updates, releases, history, lists atomic.Int32
	wire, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
		Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "new", req.URL.Query().Get("version"))
			if strings.HasSuffix(req.URL.Path, "/wait") {
				return machineResponse(req, ""), nil
			}
			history.Add(1)
			if mode == "wrapped failure" {
				select {
				case <-ready:
				case <-ctx.Done():
					return nil, ctx.Err()
				}

				return machineResponse(req, "{}"), nil
			}
			if sameGroup {
				// Fail the sibling while this version read is in flight.
				// The worker must be canceled, but the read can still finish.
				close(ready)
				<-unpackCtx.Done()
				assert.ErrorContains(t, context.Cause(unpackCtx), "temporary failure")
				deadline, ok := req.Context().Deadline()
				assert.True(t, ok)
				assert.LessOrEqual(t, time.Until(deadline), time.Second)
				assert.NoError(t, req.Context().Err())
				switch mode {
				case "deploy canceled":
					cancel()
					assert.ErrorIs(t, req.Context().Err(), context.Canceled)
				case "missing history":
					return machineResponse(req, "{}"), nil
				}
			}

			return machineResponse(req, failedUnpack), nil
		}),
	})
	require.NoError(t, err)
	old, plan := &AppState{}, &AppState{}
	for _, id := range []string{"unpack", "worker"} {
		t.Cleanup(func() { healthChecksPassed.Delete(id) })
		old.Machines = append(old.Machines, &fly.Machine{
			ID: id, State: "started", Version: "old", InstanceID: "old", HostStatus: fly.HostStatusOk,
			Config: &fly.MachineConfig{Image: "example:v1", Metadata: map[string]string{"fly_process_group": id}},
		})
		plan.Machines = append(plan.Machines, &fly.Machine{ID: id, State: "started", Config: &fly.MachineConfig{Image: "example:v2"}})
	}
	if sameGroup {
		old.Machines[1].Config.Metadata["fly_process_group"] = "unpack"
		if mode == "warm and cold" {
			old.Machines[1].State, plan.Machines[1].State = "stopped", "stopped"
		}
	}
	client := &mock.FlapsClient{
		AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: id}}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error {
			releases.Add(1)

			return nil
		},
		UpdateFunc: func(callCtx context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
			updates.Add(1)
			if in.ID == "worker" {
				if mode == "wrapped failure" {
					// An unrelated terminal check can wrap the first worker's
					// failure without having seen any image size diagnostic.
					close(ready)
					<-callCtx.Done()

					return nil, &unrecoverableError{err: context.Cause(callCtx)}
				}
				if sameGroup {
					select {
					case <-ready:
					case <-callCtx.Done():
						return nil, callCtx.Err()
					}
				}

				return nil, errors.New("temporary failure")
			}

			unpackCtx = callCtx
			accepted := &fly.Machine{ID: in.ID, Version: "new", InstanceID: "new", Config: in.Config, ImageRef: fly.MachineImageRef{Digest: unpackDigest}}
			if mode == "legacy update" {
				accepted.Version = ""
			}

			return accepted, nil
		},
		WaitFunc:              wire.Wait,
		GetFunc:               func(context.Context, string, string) (*fly.Machine, error) { return old.Machines[0], nil },
		GetMachineVersionFunc: wire.GetMachineVersion,
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			lists.Add(1)

			return nil, errors.New("entered recovery")
		},
	}
	md := &machineDeployment{
		app: &flaps.App{Name: "app"}, appConfig: &appconfig.Config{AppName: "app", Processes: map[string]string{"unpack": "web", "worker": "work"}},
		io: iostreams.FromContext(ctx), flapsClient: client, maxUnavailable: 2, deployRetries: 1,
		leaseTimeout: time.Minute, leaseDelayBetween: time.Hour, waitTimeout: time.Second,
		deployRetryBackoff: func(int) time.Duration { return 0 },
	}
	err = md.updateMachinesWRecovery(ctx, old, old, plan, nil, updateMachineSettings{pushForward: true, skipHealthChecks: true, skipSmokeChecks: true})
	switch mode {
	case "deploy canceled":
		require.ErrorIs(t, err, context.Canceled)
	case "missing history", "wrapped failure":
		require.ErrorContains(t, err, "entered recovery")
	default:
		require.ErrorContains(t, err, "8GiB uncompressed")
	}
	require.Equal(t, mode == "missing history" || mode == "wrapped failure", lists.Load() > 0)
	require.EqualValues(t, 2, updates.Load())
	require.EqualValues(t, 1, history.Load())
	require.EqualValues(t, 2, releases.Load())
}
