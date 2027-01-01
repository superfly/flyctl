package machine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestUpdateSettledReadback(t *testing.T) {
	for _, tc := range []struct {
		name, version, state string
		success              bool
	}{
		{"destroying", "accepted", "destroying", true},
		{"promoted", "accepted", "started", true},
		{"failed", "accepted", "failed", false},
		{"superseded", "newer", "started", false},
		{"unknown", "", "started", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.FlapsClient{
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
				GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
					return &fly.Machine{InstanceID: tc.version, State: tc.state}, nil
				}}
			ctx := flapsutil.NewContextWithClient(t.Context(), client)
			m, err := waitForUpdate(ctx, "app", &fly.Machine{Version: "previous"}, &fly.Machine{ID: "m", InstanceID: "accepted"}, 3*time.Second, true)
			if (err == nil) != tc.success || (tc.success && m.State != tc.state) {
				t.Fatalf("machine=%v error=%v", m, err)
			}
		})
	}
}

func TestFailedCandidateVersion(t *testing.T) {
	for _, tc := range []struct {
		name, previousVersion, previousInstance, currentVersion, currentInstance string
		confirmed                                                                bool
	}{
		{"legacy previous", "", "old", "old", "old", true},
		{"legacy current", "old", "old", "", "old", true},
		{"both legacy", "", "old", "", "old", true},
		{"conflicting previous", "old", "other", "", "old", false},
		{"conflicting current", "", "old", "old", "other", false},
		{"missing current instance", "", "old", "old", "", false},
		{"unknown version", "", "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := &fly.Machine{ID: "m", Version: tc.previousVersion, InstanceID: tc.previousInstance}
			target := &fly.Machine{ID: "m", Version: "new", InstanceID: "new"}
			client := &mock.FlapsClient{
				GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
					return &fly.Machine{ID: "m", Version: tc.currentVersion, InstanceID: tc.currentInstance, State: "started", HostStatus: fly.HostStatusOk}, nil
				},
			}
			waitErr := &flaps.FlapsError{ResponseStatusCode: http.StatusConflict, OriginalError: errors.New("machine reached terminal state failed")}
			_, err := VerifyUpdateApplied(t.Context(), client, "app", previous, target, waitErr)
			var failed *FailedCandidateError
			if err == nil || errors.As(err, &failed) != tc.confirmed {
				t.Fatalf("got %T (%v), want confirmed failure = %v", err, err, tc.confirmed)
			}
		})
	}
}

func TestUpdateUsesCallerDeadline(t *testing.T) {
	for _, phase := range []string{"poll backoff", "replacing readback", "throttled confirmation"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &mock.FlapsClient{
					WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
						if phase == "poll backoff" {
							return &flaps.FlapsError{ResponseStatusCode: 408, OriginalError: errors.New(replacingPollMessage)}
						}
						return nil
					},
					GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
						if phase == "throttled confirmation" {
							return nil, &flaps.FlapsError{ResponseStatusCode: http.StatusTooManyRequests, OriginalError: errors.New("rate limited")}
						}
						return &fly.Machine{InstanceID: "accepted", State: "replacing"}, nil
					},
				}
				target := &fly.Machine{ID: "m", InstanceID: "accepted", Config: &fly.MachineConfig{Restart: &fly.MachineRestart{Policy: fly.MachineRestartPolicyNo}}}
				start := time.Now()
				ctx, cancel := context.WithTimeout(flapsutil.NewContextWithClient(t.Context(), client), 50*time.Millisecond)
				defer cancel()
				_, err := waitForUpdate(ctx, "app", &fly.Machine{Version: "previous"}, target, time.Minute, true)
				if phase == "throttled confirmation" {
					if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "machine m to version accepted") || time.Since(start) != 50*time.Millisecond {
						t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
					}
					return
				}
				var timeout WaitTimeoutErr
				if !errors.As(err, &timeout) || timeout.machineID != target.ID || timeout.desiredState != "settled" || time.Since(start) != 50*time.Millisecond {
					t.Fatalf("elapsed=%s err=%v", time.Since(start), err)
				}
			})
		})
	}
}

func TestUpdateThrottledConfirmation(t *testing.T) {
	throttled := &flaps.FlapsError{ResponseStatusCode: http.StatusTooManyRequests, OriginalError: errors.New("rate limit exceeded")}
	for _, tc := range []struct {
		name, version, state, want string
		secondErr                  error
	}{
		{"batch", "v2", "stopped", "rate limit exceeded", nil},
		{"confirmed", "v2", "stopped", "", nil},
		{"unreachable host", "v2", "stopped", "", nil},
		{"failed", "v2", "failed", "entered", nil},
		{"superseded", "v3", "started", "superseded", nil},
		{"destroying", "v2", "destroying", "", nil},
		{"destroyed", "v2", "destroyed", "", nil},
		{"archived", "v2", "archived", "", nil},
		{"wrong Machine", "v2", "destroyed", "rate limit exceeded", nil},
		{"superseded before deletion", "v3", "destroyed", "superseded", nil},
		{"still throttled", "", "", "rate limit exceeded", throttled},
		{"missing", "", "", "machine not found", &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound, OriginalError: errors.New("machine not found")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				updates, reads, waits := 0, 0, 0
				start := time.Now()
				client := &mock.FlapsClient{
					UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
						updates++
						return &fly.Machine{ID: "m", Version: "v2"}, nil
					},
					WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
						waits++
						return nil
					},
					GetFunc: func(_ context.Context, app, id string) (*fly.Machine, error) {
						reads++
						if app != "app" || id != "m" || reads > 2 {
							t.Fatalf("unexpected read %d for %s/%s", reads, app, id)
						}
						if reads == 1 {
							return nil, throttled
						}
						if tc.secondErr != nil {
							return nil, tc.secondErr
						}

						status := fly.HostStatusOk
						switch tc.name {
						case "unreachable host":
							status = fly.HostStatusUnreachable
						case "wrong Machine":
							id = "other"
						}

						return &fly.Machine{ID: id, Version: tc.version, State: tc.state, HostStatus: status}, nil
					},
				}
				io, _, _, _ := iostreams.Test()
				ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), io), client)
				run, wantReads, delay := UpdateSingle, 2, 2*time.Second
				if tc.name == "batch" {
					run, wantReads, delay = Update, 1, 0
				}
				err := run(ctx, "app", &fly.Machine{ID: "m", Version: "v1"}, &fly.LaunchMachineInput{Timeout: 5})
				if updates != 1 || reads != wantReads || waits != 1 || time.Since(start) != delay {
					t.Fatalf("updates=%d reads=%d waits=%d elapsed=%s", updates, reads, waits, time.Since(start))
				}
				if tc.want == "" {
					if err != nil {
						t.Fatal(err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error=%v, want %q", err, tc.want)
				}
			})
		})
	}
}

func TestUpdateAfterMachineLookupMiss(t *testing.T) {
	for _, tc := range []struct {
		name, id, version, state, want string
	}{
		{"failed", "m", "v2", "failed", "entered"},
		{"superseded", "m", "v3", "started", "superseded"},
		{"deleted", "m", "v2", "destroyed", "machine not found"},
		{"previous version archived", "m", "v1", "archived", "machine not found"},
		{"wrong Machine", "other", "v2", "started", "machine not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			client := &mock.FlapsClient{
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
				GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
					reads++
					if reads == 1 {
						return nil, &flaps.FlapsError{ResponseStatusCode: 404, OriginalError: errors.New("machine not found")}
					}
					return &fly.Machine{ID: tc.id, Version: tc.version, State: tc.state, HostStatus: fly.HostStatusOk}, nil
				},
			}
			ctx := flapsutil.NewContextWithClient(t.Context(), client)
			_, err := waitForUpdate(ctx, "app", &fly.Machine{ID: "m", Version: "v1"}, &fly.Machine{ID: "m", Version: "v2"}, time.Second, true)
			if reads != 2 || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("reads=%d err=%v, want %q", reads, err, tc.want)
			}
		})
	}
}
