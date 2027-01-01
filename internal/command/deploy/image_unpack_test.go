package deploy

import (
	"context"
	"errors"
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
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/statuslogger"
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
			err = md.verifyDeployUpdate(ctx, old, target, waitErr)
			require.ErrorContains(t, err, "remains on previous version")
			require.Equal(t, wantReads, history)
			var terminal *unrecoverableError
			require.Equal(t, tc.stop, errors.As(err, &terminal))
			require.NotContains(t, err.Error(), "/private")
		})
	}
}

// Hold the confirmed failure until the sibling's retryable error has
// canceled the group. The inner errgroup will return the sibling's error.
type unpackFailureLogger struct {
	statuslogger.StatusLogger
	statuslogger.StatusLine
	onFailure func()
}

func (l *unpackFailureLogger) Line(i int) statuslogger.StatusLine {
	if i == 0 {
		return l
	}
	return l.StatusLogger.Line(i)
}

func (l *unpackFailureLogger) LogStatus(status statuslogger.Status, msg string) {
	if status == statuslogger.StatusFailure && strings.Contains(msg, "8GiB uncompressed") {
		l.onFailure()
	}
	l.StatusLine.LogStatus(status, msg)
}

func TestDeployUnpackStopsRecovery(t *testing.T) {
	for _, mode := range []string{"separate groups", "same group", "warm and cold", "legacy update"} {
		t.Run(mode, func(t *testing.T) { testDeployUnpackStopsRecovery(t, mode) })
	}
}

func testDeployUnpackStopsRecovery(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(withQuietIOStreams(t.Context()), 5*time.Second)
	defer cancel()
	sameGroup := mode == "same group" || mode == "warm and cold"
	ready := make(chan struct{})
	var unpackCtx context.Context
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	var updates, releases, history atomic.Int32
	wire, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
		Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "new", req.URL.Query().Get("version"))
			if strings.HasSuffix(req.URL.Path, "/wait") {
				return machineResponse(req, ""), nil
			}
			history.Add(1)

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
	logger := statuslogger.Create(ctx, 2, true)
	defer logger.Destroy(false)
	if sameGroup {
		old.Machines[1].Config.Metadata["fly_process_group"] = "unpack"
		if mode == "warm and cold" {
			old.Machines[1].State, plan.Machines[1].State = "stopped", "stopped"
		}
		logger = &unpackFailureLogger{StatusLogger: logger, StatusLine: logger.Line(0), onFailure: func() {
			close(ready)
			<-unpackCtx.Done()
			assert.ErrorContains(t, context.Cause(unpackCtx), "temporary failure")
		}}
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
			return nil, errors.New("unexpected recovery")
		},
	}
	md := &machineDeployment{
		app: &flaps.App{Name: "app"}, appConfig: &appconfig.Config{AppName: "app", Processes: map[string]string{"unpack": "web", "worker": "work"}},
		io: iostreams.FromContext(ctx), flapsClient: client, maxUnavailable: 2, deployRetries: 1,
		leaseTimeout: time.Minute, leaseDelayBetween: time.Hour, waitTimeout: 5 * time.Second,
		deployRetryBackoff: func(int) time.Duration { return 0 },
	}
	err = md.updateMachinesWRecovery(ctx, old, old, plan, logger, updateMachineSettings{pushForward: true, skipHealthChecks: true, skipSmokeChecks: true})
	require.ErrorContains(t, err, "8GiB uncompressed")
	require.EqualValues(t, 2, updates.Load())
	require.EqualValues(t, 1, history.Load())
	require.EqualValues(t, 2, releases.Load())
}
