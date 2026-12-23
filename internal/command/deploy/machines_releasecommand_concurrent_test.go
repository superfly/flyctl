package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestConcurrentReleaseCommandsRunSerially(t *testing.T) {
	testConcurrentReleaseCommands(t, http.StatusConflict)
}

const cleanupRateLimit = "resource_exhausted: rate limit exceeded"

func TestConcurrentReleaseCommandCleanup429(t *testing.T) {
	testConcurrentReleaseCommands(t, http.StatusTooManyRequests)
}

func TestConcurrentReleaseCommandCleanup503(t *testing.T) {
	testConcurrentReleaseCommands(t, http.StatusServiceUnavailable)
}

func testConcurrentReleaseCommands(t *testing.T, cleanupStatus int) {
	t.Helper()
	const machinesPath = "/v1/apps/test-app/machines"

	var (
		mu           sync.Mutex
		machines     = map[string]*fly.Machine{}
		starts       = map[string]int{}
		launches     int
		nextStatus   = cleanupStatus
		cleanedUp    bool
		firstStarted = make(chan struct{})
		renewed      = make(chan struct{}, 1)
		destroyTried = make(chan bool, 1)
		finishFirst  = make(chan struct{})
		secondEarly  bool
	)

	transport := releaseStartTransport(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		var body any
		path := strings.TrimPrefix(r.URL.Path, machinesPath)

		switch {
		case r.Method == http.MethodPost && path == "":
			var input fly.LaunchMachineInput
			require.NoError(t, json.NewDecoder(r.Body).Decode(&input))
			mu.Lock()
			launches++
			id := fmt.Sprintf("release-%d", launches)
			if launches == 2 {
				select {
				case <-finishFirst:
					secondEarly = !cleanedUp
				default:
					secondEarly = true
				}
			}
			m := &fly.Machine{ID: id, InstanceID: id + "-version", State: fly.MachineStateStopped, Config: input.Config}
			m.ImageRef.Digest = "sha256:" + strings.Repeat("a", 64)
			if input.LeaseTTL > 0 {
				m.LeaseNonce = id + "-lease"
			}
			machines[id] = m
			body = m
			mu.Unlock()

		case r.Method == http.MethodPost && strings.HasSuffix(path, "/lease"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/lease")
			mu.Lock()
			m := machines[id]
			nonce := r.Header[flaps.NonceHeader][0]
			if id == "release-1" && starts[id] == 1 && r.Context().Err() == nil && nonce == m.LeaseNonce {
				select {
				case renewed <- struct{}{}:
				default:
				}
			}
			body = fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce, Version: m.InstanceID, ExpiresAt: time.Now().Add(time.Minute).Unix()}}
			mu.Unlock()

		case r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/start")
			mu.Lock()
			starts[id]++
			if id == "release-1" && starts[id] == 1 {
				close(firstStarted)
			}
			mu.Unlock()
			body = fly.MachineStartResponse{Status: "success", PreviousState: fly.MachineStateStopped}

		case r.Method == http.MethodDelete && strings.HasSuffix(path, "/lease"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/lease")
			mu.Lock()
			if m := machines[id]; m != nil {
				m.LeaseNonce = ""
			}
			mu.Unlock()

		case r.Method == http.MethodDelete:
			id := strings.TrimPrefix(path, "/")
			mu.Lock()
			m := machines[id]
			leased := m != nil && m.LeaseNonce != "" && len(r.Header[flaps.NonceHeader]) == 0
			if leased {
				status = nextStatus
				body = map[string]string{"error": http.StatusText(status)}
				switch status {
				case http.StatusTooManyRequests:
					nextStatus = http.StatusConflict
					body = map[string]string{"error": cleanupRateLimit}
				case http.StatusConflict:
					body = map[string]string{"error": "aborted: lease currently held by another deploy"}
				}
			} else if m != nil {
				m.State = fly.MachineStateDestroyed
				cleanedUp = true
			}
			mu.Unlock()
			select {
			case destroyTried <- leased:
			default:
			}

		case r.Method == http.MethodGet && strings.HasSuffix(path, "/wait"):
			id := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/wait")
			if r.URL.Query().Get("state") == fly.MachineStateDestroyed {
				if id == "release-1" {
					select {
					case <-finishFirst:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				mu.Lock()
				if m := machines[id]; m != nil {
					m.State = fly.MachineStateDestroyed
				}
				mu.Unlock()
			}

		case r.Method == http.MethodGet:
			id := strings.TrimPrefix(path, "/")
			mu.Lock()
			m := machines[id]
			if m == nil {
				status = http.StatusNotFound
			} else {
				copy := *m
				if copy.State == fly.MachineStateDestroyed {
					copy.Events = []*fly.MachineEvent{
						{ID: id + "-exit", Type: "exit", Status: "stopped", Request: &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{ExitCode: 0}}},
						{ID: id + "-start", Type: "start", Status: "started"},
					}
				}
				body = &copy
			}
			mu.Unlock()

		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL)
		}

		var payload []byte
		if body != nil {
			var err error
			payload, err = json.Marshal(body)
			require.NoError(t, err)
		}

		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(payload))), Request: r}, nil
	})
	client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Transport: transport})
	require.NoError(t, err)

	releaseTimeout := time.Second
	if cleanupStatus == http.StatusTooManyRequests {
		releaseTimeout = 5 * time.Second
	}
	newDeployment := func(existing []*fly.Machine) (*machineDeployment, context.Context) {
		ios, _, _, _ := iostreams.Test()
		flags := pflag.NewFlagSet("deploy", pflag.ContinueOnError)
		flags.Bool("verbose", false, "")
		ctx := flag.NewContext(config.NewContext(iostreams.NewContext(t.Context(), ios), &config.Config{}), flags)
		ctx = appconfig.WithName(ctx, "test-app")

		return &machineDeployment{
			app: &flaps.App{Name: "test-app"}, appConfig: &appconfig.Config{AppName: "test-app", Deploy: &appconfig.Deploy{ReleaseCommand: "true"}},
			apiClient: &mock.Client{GetAppLogsFunc: func(context.Context, string, string, string, string) ([]fly.LogEntry, string, error) {
				return []fly.LogEntry{{Timestamp: time.Now().Format(time.RFC3339Nano), Message: "Main child exited normally with code: 0"}}, "", nil
			}},
			flapsClient: client, io: ios, colorize: ios.ColorScheme(), img: "registry.example.invalid/test-app:fixture",
			machineSet: machine.NewMachineSet(client, ios, "test-app", nil, false), releaseCommandMachine: machine.NewMachineSet(client, ios, "test-app", existing, true),
			releaseId: "fixture-release", waitTimeout: time.Second, releaseCmdTimeout: releaseTimeout, leaseTimeout: DefaultLeaseTtl, leaseDelayBetween: 100 * time.Millisecond,
		}, ctx
	}

	first, firstCtx := newDeployment(nil)
	firstResult := make(chan error, 1)
	go func() { firstResult <- first.runReleaseCommand(firstCtx, "release") }()
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first release command did not start")
	}

	mu.Lock()
	firstMachine := *machines["release-1"]
	firstMachine.LeaseNonce = ""
	mu.Unlock()
	second, secondCtx := newDeployment([]*fly.Machine{&firstMachine})
	secondResult := make(chan error, 1)
	go func() { secondResult <- second.runReleaseCommand(secondCtx, "release") }()

	select {
	case leased := <-destroyTried:
		require.True(t, leased, "the active release command was not protected by a lease")
	case <-time.After(time.Second):
		t.Fatal("second deploy did not try to clean up the first release command")
	}
	select {
	case <-renewed:
	case <-time.After(time.Second):
		t.Fatal("running command lease was not renewed after Start")
	}
	if cleanupStatus == http.StatusTooManyRequests {
		// Keep the first command running through the retry. It must still own the lease.
		select {
		case leased := <-destroyTried:
			require.True(t, leased)
		case err := <-secondResult:
			close(finishFirst)
			require.NoError(t, <-firstResult)
			t.Fatalf("second deploy returned before the first finished: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("second deploy did not retry cleanup")
		}
	}
	if cleanupStatus == http.StatusServiceUnavailable {
		secondErr := <-secondResult
		close(finishFirst)
		require.NoError(t, <-firstResult)
		var apiErr *flaps.FlapsError
		require.ErrorAs(t, secondErr, &apiErr)
		require.Equal(t, http.StatusServiceUnavailable, apiErr.ResponseStatusCode)
		require.Equal(t, 1, launches)
		require.Equal(t, map[string]int{"release-1": 1}, starts)

		return
	}
	close(finishFirst)
	require.NoError(t, <-firstResult)
	require.NoError(t, <-secondResult)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, launches)
	require.False(t, secondEarly, "second release command launched before the first finished and cleanup succeeded")
	require.Equal(t, map[string]int{"release-1": 1, "release-2": 1}, starts)
}

func TestReleaseCommandShortLease(t *testing.T) {
	for _, ttl := range []time.Duration{time.Millisecond, time.Second, time.Second + time.Nanosecond, 1500 * time.Millisecond} {
		duration := deploymentLeaseDuration(&ttl)
		md := machineDeployment{leaseTimeout: duration, leaseDelayBetween: deploymentLeaseRefreshDelay(duration)}
		require.Equal(t, 2*time.Second, md.releaseCommandLeaseDuration())
		require.Equal(t, time.Second/3, md.releaseCommandLeaseRefreshDelay())
	}
}

type releaseCommandCleanupProbe struct {
	machine.LeasableMachine
	destroy func(context.Context) error
}

func (p releaseCommandCleanupProbe) Destroy(ctx context.Context, _ bool) error {
	return p.destroy(ctx)
}

func (p releaseCommandCleanupProbe) Machine() *fly.Machine {
	return &fly.Machine{ID: "old-release"}
}

// Model a parent whose deadline has passed but whose Done channel hasn't closed yet.
type cleanupDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c cleanupDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func TestReleaseCommandCleanupRateLimit(t *testing.T) {
	throttled := &flaps.FlapsError{ResponseStatusCode: 429, OriginalError: errors.New(cleanupRateLimit)}
	other := &flaps.FlapsError{ResponseStatusCode: 429, OriginalError: errors.New(cleanupRateLimit + " elsewhere")}
	unavailable := &flaps.FlapsError{ResponseStatusCode: 503, OriginalError: errors.New(cleanupRateLimit)}
	for _, tc := range []struct {
		name           string
		first, second  error
		timeout        time.Duration
		cancelAfter    time.Duration
		parentDeadline time.Duration
		wantCalls      int
		wantErr        error
	}{
		{name: "auto removed", first: throttled, second: flaps.ErrFlapsNotFound, wantCalls: 2},
		{name: "still throttled", first: throttled, second: throttled, wantCalls: 2, wantErr: throttled},
		{name: "other 429", first: other, wantCalls: 1, wantErr: other},
		{name: "wrong status", first: unavailable, wantCalls: 1, wantErr: unavailable},
		{name: "short budget", first: throttled, timeout: 50 * time.Millisecond, wantCalls: 1, wantErr: context.DeadlineExceeded},
		{name: "deadline at retry", first: throttled, parentDeadline: time.Second, wantCalls: 1, wantErr: context.DeadlineExceeded},
		{name: "canceled", first: throttled, cancelAfter: 100 * time.Millisecond, wantCalls: 1, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAfter > 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				start := time.Now()
				if tc.parentDeadline > 0 {
					ctx = cleanupDeadlineContext{ctx, start.Add(tc.parentDeadline)}
				}
				calls := 0
				probe := releaseCommandCleanupProbe{destroy: func(context.Context) error {
					calls++
					if calls == 1 {
						return fmt.Errorf("destroy: %w", tc.first)
					}
					require.Equal(t, time.Second, time.Since(start))

					return tc.second
				}}
				md := machineDeployment{releaseCmdTimeout: tc.timeout}
				err := md.destroyOldReleaseCommandMachine(ctx, probe)
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, tc.wantCalls, calls)
			})
		})
	}
}

func TestReleaseCommandCleanupWaitBudget(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Minute} {
		ctx, cancel := context.WithCancel(t.Context())
		md := machineDeployment{releaseCmdTimeout: timeout}
		probe := releaseCommandCleanupProbe{destroy: func(waitCtx context.Context) error {
			_, bounded := waitCtx.Deadline()
			require.Equal(t, timeout > 0, bounded)
			cancel()
			return waitCtx.Err()
		}}
		require.ErrorIs(t, md.destroyOldReleaseCommandMachine(ctx, probe), context.Canceled)
		cancel()
	}
}
