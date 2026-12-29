package machine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

// Ensure invalid preflight configuration retains its bounded cause and never
// applies an update, while lease release and timeout behavior remain unchanged.
func TestRunUpdateErrors(t *testing.T) {
	tests := []struct {
		name       string
		storedCPUs int
		flags      []string
		reason     string
		timeout    bool
	}{
		{name: "invalid CPUs", flags: []string{"--vm-cpus", "3"}, reason: "invalid number of CPUs"},
		{name: "invalid memory increment", flags: []string{"--vm-memory", "10"}, reason: "invalid memory size"},
		{name: "memory too low", storedCPUs: 4, flags: []string{"--vm-memory", "256"}, reason: "memory size for config is too low"},
		{name: "memory too high", storedCPUs: 4, flags: []string{"--vm-memory", "16384"}, reason: "memory size for config is too high"},
		{name: "wait deadline", flags: []string{"--wait-timeout", "1"}, timeout: true, reason: "timeout reached waiting for machine's state to change"},
		{name: "successful update", flags: []string{"--vm-memory", "512"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := &fly.Machine{ID: "target", Version: "fixture-version", State: "stopped", Region: "ord", HostStatus: fly.HostStatusOk, Config: &fly.MachineConfig{Image: "example/image:latest", Guest: &fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 256}}}
			if tt.storedCPUs != 0 {
				source.Config.Guest.CPUs = tt.storedCPUs
				source.Config.Guest.MemoryMB = 2048
			}
			var updateStarted time.Time
			updates, waits, releases := 0, 0, 0
			client := &mock.FlapsClient{
				GetFunc: func(_ context.Context, app, id string) (*fly.Machine, error) {
					require.Equal(t, "update-errors", app)
					require.Equal(t, source.ID, id)

					return source, nil
				},
				AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, app, id, nonce string) error {
					releases++
					require.Equal(t, "nonce", nonce)

					return nil
				},
				UpdateFunc: func(_ context.Context, app string, input fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					updates++
					updateStarted = time.Now()
					require.Equal(t, "update-errors", app)
					require.Equal(t, source.ID, input.ID)
					require.Equal(t, "nonce", nonce)
					if tt.reason == "" {
						require.Equal(t, 512, input.Config.Guest.MemoryMB)
					}

					return source, nil
				},
				WaitFunc: func(ctx context.Context, _ string, _ string, _ ...flaps.WaitOption) error {
					waits++
					if tt.timeout {
						deadline, ok := ctx.Deadline()
						require.True(t, ok)
						require.False(t, deadline.Before(updateStarted.Add(time.Second)))
						require.False(t, deadline.After(time.Now().Add(time.Second)))
						<-ctx.Done()

						return ctx.Err()
					}

					return nil
				},
			}
			cmd := newUpdate()
			require.NoError(t, cmd.ParseFlags(append([]string{source.ID, "--yes"}, tt.flags...)))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = appconfig.WithName(ctx, "update-errors")
			ctx = flapsutil.NewContextWithClient(ctx, client)
			err := runUpdate(ctx)
			require.Equal(t, 1, releases)
			if tt.reason == "" {
				require.NoError(t, err)
				require.Equal(t, 1, updates)
				require.Equal(t, 1, waits)
				require.Contains(t, out.String(), "updated successfully!")

				return
			}
			require.EqualError(t, err, tt.reason)
			require.NotContains(t, out.String(), "updated successfully!")
			if tt.timeout {
				var converted flyerr.GenericErr
				require.ErrorAs(t, err, &converted)
				require.Contains(t, converted.Descript, "more than 1s to reach \"settled\"")
				require.Contains(t, converted.Suggest, "--wait-timeout")
				require.Equal(t, 1, updates)
				require.Equal(t, 1, waits)
			} else {
				require.Equal(t, tracing.WorkflowErrorMachineConfigurationInvalid, tracing.WorkflowErrorCodeFor(err), "returned type %T", err)
				require.Zero(t, updates)
				require.Zero(t, waits)
			}
		})
	}
}

func TestRunUpdateObservation(t *testing.T) {
	const app, id = "selected-app", "abc123"
	const path = "/v1/apps/" + app + "/machines/" + id
	const unconfirmed = "Machine abc123 update was submitted, but fly couldn't confirm version v2 because access was denied."
	const healthDenied = "Machine abc123 was updated to version v2, but access to its health checks was denied."
	for _, tc := range []struct {
		name    string
		refuse  string
		status  int
		wantErr string
	}{
		{"submission refused", "submit", 403, "polling denied"},
		{"wait unauthorized", "wait", 401, unconfirmed},
		{"promotion read forbidden", "confirm", 403, unconfirmed},
		{"failed-version probe forbidden", "probe", 403, unconfirmed},
		{"health retry forbidden", "health-retry", 403, healthDenied},
		{"health read forbidden", "health", 403, healthDenied},
		{"health read unauthorized", "health", 401, healthDenied},
		{"health of replacement", "replace", 0, "expected version v2"},
		{"canceled wait", "cancel", 0, "context canceled"},
		{"matching healthy version", "", 0, ""},
		{"transient Machine miss during wait", "miss-wait", 0, ""},
		{"transient Machine miss during confirmation", "miss-read", 0, ""},
		{"unreachable after missed wait", "wait-unreachable", 0, "machine not found"},
		{"unreachable after missed confirmation", "read-unreachable", 0, "machine not found"},
		{"Machine deleted after missed wait", "deleted", 0, "machine not found"},
		{"Machine missing on both reads", "both", 0, "machine not found"},
		{"Machine missing during failed-version probe", "miss-probe", 0, "machine not found"},
		{"persistent Machine miss", "gone", 0, "machine not found"},
		{"version not found", "version", 0, "version not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var updates, waits, releases, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stage, version := "", "v1"
				switch r.Method + " " + r.URL.Path {
				case "GET " + path:
					if updates.Load() != 0 {
						version = "v2"
						stage = "confirm"
						read := reads.Add(1)
						if (tc.refuse == "wait-unreachable" && read == 1) || (tc.refuse == "read-unreachable" && read == 2) {
							fmt.Fprint(w, `{"id":"abc123","state":"started","version":"v2","host_status":"unreachable","incomplete_config":{"checks":{"web":{"type":"tcp","port":8080}}}}`)
							return
						}
						if read > waits.Load() {
							stage = "health"
							if tc.refuse == "health-retry" {
								if reads.Load() == 2 {
									w.WriteHeader(http.StatusBadRequest)
									fmt.Fprint(w, `{"error":"temporary read error"}`)
									return
								}
								stage = "health-retry"
							}
							if tc.refuse == "replace" {
								version = "v3"
							}
						} else if tc.refuse == "deleted" {
							fmt.Fprint(w, `{"id":"abc123","state":"destroyed","version":"v2","host_status":"ok"}`)
							return
						} else if tc.refuse == "probe" || tc.refuse == "miss-probe" {
							version = "v1"
						}
					}
				case "POST " + path + "/lease":
					fmt.Fprint(w, `{"data":{"nonce":"fixture","version":"v1"}}`)
					return
				case "DELETE " + path + "/lease":
					releases.Add(1)
					fmt.Fprint(w, "{}")
					return
				case "POST " + path:
					updates.Add(1)
					stage, version = "submit", "v2"
				case "GET " + path + "/wait":
					waits.Add(1)
					assert.Equal(t, "v2", r.URL.Query().Get("version"))
					stage = "wait"
					if r.URL.Query().Get("state") == "failed" {
						stage = "probe"
					} else {
						assert.Equal(t, "settled", r.URL.Query().Get("state"))
					}
					if tc.refuse == "cancel" {
						cancel()
						<-r.Context().Done()
						return
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if stage == "wait" && tc.refuse == "version" {
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"error":"version not found"}`)
					return
				}
				missWait := tc.refuse == "miss-wait" || tc.refuse == "wait-unreachable" || tc.refuse == "deleted" || tc.refuse == "both"
				missRead := tc.refuse == "miss-read" || tc.refuse == "read-unreachable" || tc.refuse == "both"
				if (stage == "wait" && waits.Load() == 1 && missWait) ||
					(stage == "confirm" && reads.Load() == 1 && missRead) ||
					(stage == "probe" && tc.refuse == "miss-probe") ||
					(stage == "confirm" && tc.refuse == "gone") {
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"error":"machine not found"}`)
					return
				}
				if tc.status != 0 && stage == tc.refuse {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, `{"error":"polling denied"}`)
					return
				}
				fmt.Fprintf(w, `{"id":"abc123","version":%q,"state":"started","region":"ord","host_status":"ok","config":{"image":"example/image:latest","guest":{"cpu_kind":"shared","cpus":1,"memory_mb":256}},"checks":[{"name":"web","status":"passing"}]}`, version)
			}))
			defer server.Close()
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{})
			require.NoError(t, err)
			cmd := newUpdate()
			require.NoError(t, cmd.ParseFlags([]string{id, "--yes", "--vm-memory", "512", "--wait-timeout", "2"}))
			ios, _, out, _ := iostreams.Test()
			ctx = appconfig.WithName(flag.NewContext(iostreams.NewContext(ctx, ios), cmd.Flags()), app)
			err = runUpdate(flapsutil.NewContextWithClient(ctx, client))
			require.EqualValues(t, 1, updates.Load())
			require.EqualValues(t, 1, releases.Load())
			switch tc.refuse {
			case "miss-wait", "miss-read":
				require.EqualValues(t, 2, waits.Load())
				require.EqualValues(t, 3, reads.Load())
			case "gone", "read-unreachable":
				require.EqualValues(t, 2, waits.Load())
				require.EqualValues(t, 2, reads.Load())
			case "miss-probe":
				require.EqualValues(t, 2, waits.Load())
				require.EqualValues(t, 1, reads.Load())
			case "deleted", "both", "version", "wait-unreachable":
				require.EqualValues(t, 1, waits.Load())
				require.EqualValues(t, 1, reads.Load())
			}
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Contains(t, out.String(), "updated successfully!")
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			require.NotContains(t, out.String(), "updated successfully!")
			if tc.status != 0 {
				var apiErr *flaps.FlapsError
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, tc.status, apiErr.ResponseStatusCode)
				if tc.refuse == "submit" {
					require.Zero(t, waits.Load())
					require.NotContains(t, err.Error(), "was submitted")
				} else {
					require.EqualError(t, err, tc.wantErr)
					require.Equal(t, "Check your credentials, then run 'fly machine status abc123 --app selected-app --json'.", flyerr.GetErrorDescription(err))
					require.EqualError(t, apiErr, "polling denied")
					wantWaits := 1
					if tc.refuse == "probe" {
						wantWaits = 2
					}
					require.EqualValues(t, wantWaits, waits.Load())
				}
			}
			if tc.refuse == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}
