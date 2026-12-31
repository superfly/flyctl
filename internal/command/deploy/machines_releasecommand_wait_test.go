package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/ctrlc"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestLateReleaseCommandMachine(t *testing.T) {
	// Initialize signal delivery outside synctest.
	hook := ctrlc.Hook(func() {})
	defer hook.Done()
	const (
		machines = "/v1/apps/test-app/machines"
		target   = machines + "/release"
		timeout  = "timeout reached"
	)
	for _, tc := range []struct {
		name                    string
		extra, starts, releases int
		wantErr                 string
	}{
		{"ready after 27 seconds", 1, 1, 1, ""},
		{"explicit five minutes", 0, 0, 1, timeout},
		{"seed", 0, 0, 1, timeout},
		{"different attempt", 0, 0, 1, timeout},
		{"expired lease", 0, 0, 1, timeout},
		{"still preparing", 1, 0, 1, timeout},
		{"canceled", 1, 0, 1, "context canceled"},
		{"replacement", 1, 0, 1, timeout},
		{"already ran", 1, 0, 1, timeout},
		{"lost lease", 1, 0, 1, timeout},
		{"refused once", 1, 2, 1, ""},
		{"lost lease after refusal", 1, 1, 1, timeout},
		{"ambiguous start", 1, 1, 0, "lost response"},
		{"failed command", 1, 1, 1, "non-zero status of 7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				began := time.Now()
				// The host clock is behind the client. Both timestamps come from it.
				hostNow := func() time.Time { return time.Now().Add(-time.Minute) }
				var m fly.Machine
				var started bool
				creates, extra, starts, releases, exits := 0, 0, 0, 0, 0
				transport := releaseStartTransport(func(r *http.Request) (*http.Response, error) {
					status := http.StatusOK
					var body any
					switch r.Method + " " + r.URL.Path {
					case "GET /v1/apps/test-app":
						status = http.StatusNotFound // Poll logs instead of connecting to NATS.
					case "POST " + machines:
						creates++
						var input fly.LaunchMachineInput
						if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
							return nil, err
						}
						if !input.SkipLaunch {
							t.Error("expected skip_launch")
						}
						m = fly.Machine{ID: "release", Version: "v", InstanceID: "v", State: "created", LeaseNonce: "ours", Config: input.Config,
							HostStatus: fly.HostStatusOk, CreatedAt: hostNow().UTC().Format(time.RFC3339), Events: []*fly.MachineEvent{
								{ID: "created", Type: "launch", Status: "created"}, {ID: "pending", Type: "launch", Status: "pending"},
							}}
						m.ImageRef.Digest = "sha256:" + strings.Repeat("a", 64)
						body = m
					case "POST " + target + "/lease", "GET " + target + "/lease":
						data := &fly.MachineLeaseData{Nonce: "ours", Version: "v", ExpiresAt: hostNow().Add(DefaultLeaseTtl).Unix()}
						if r.Method == http.MethodGet {
							if tc.name == "expired lease" {
								data.ExpiresAt = hostNow().Unix()
							}
							if (tc.name == "lost lease" && extra > 0) || (tc.name == "lost lease after refusal" && starts > 0) {
								data.Nonce = "theirs"
							}
						}
						body = fly.MachineLease{Status: "success", Data: data}
					case "DELETE " + target + "/lease":
						releases++
					case "GET " + target + "/wait":
						q := r.URL.Query()
						if q.Get("state") != "stopped" {
							break
						}
						if q.Get("version") == "" {
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						extra++
						if q.Get("version") != "v" || time.Since(began) != 5*time.Minute {
							t.Error("expected one pinned wait at the default deadline")
						}
						switch tc.name {
						case "canceled":
							cancel()
						case "still preparing":
							<-r.Context().Done()
						default:
							time.Sleep(27 * time.Second)
							m.State = "stopped"
							m.Events = append([]*fly.MachineEvent{{ID: "built", Type: "update", Status: "stopped"}}, m.Events...)
						}
					case "GET " + target:
						current := m
						current.LeaseNonce = ""
						if started {
							exits++
							code := 0
							if tc.name == "failed command" {
								code = 7
							}
							current.State = "destroyed"
							current.Events = []*fly.MachineEvent{{ID: "exit", Type: "exit", Status: "stopped", Request: &fly.MachineRequest{ExitEvent: &fly.MachineExitEvent{ExitCode: code}}}, {ID: "start", Type: "start", Status: "started"}}
						} else if tc.name == "different attempt" {
							current.Config.Metadata[releaseCommandAttemptKey] = "other"
						} else if extra > 0 {
							switch tc.name {
							case "replacement":
								current.Version = "next"
							case "already ran":
								current.Events = append(current.Events, &fly.MachineEvent{ID: "start", Type: "start", Status: "started"})
							}
						}
						body = current
					case "POST " + target + "/start":
						starts++
						d, ok := r.Context().Deadline()
						if time.Since(began) >= 330*time.Second || !ok || time.Until(d) > DefaultLeaseTtl-time.Second ||
							r.Header.Get("Fly-Machine-Start-From-Event") != "built" || !slices.Equal(r.Header[flaps.NonceHeader], []string{"ours"}) {
							t.Error("unprotected Start")
						}
						switch {
						case starts == 1 && (tc.name == "refused once" || tc.name == "lost lease after refusal"):
							status = http.StatusPreconditionFailed
							body = map[string]string{"error": "failed_precondition: machine build not ready, retry the start request"}
						case tc.name == "ambiguous start":
							status = http.StatusServiceUnavailable
							body = map[string]string{"error": "lost response"}
						default:
							started = true
							body = fly.MachineStartResponse{PreviousState: "stopped"}
						}
					default:
						return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL)
					}
					b, err := json.Marshal(body)
					resp := machineResponse(r, string(b))
					resp.StatusCode = status

					return resp, err
				})
				client, err := flapsutil.NewClientWithOptions(ctx, flaps.NewClientOpts{Tokens: tokens.Parse("test-token"), Transport: transport})
				require.NoError(t, err)
				ios, _, _, _ := iostreams.Test()
				ctx = flag.NewContext(config.NewContext(iostreams.NewContext(ctx, ios), &config.Config{}), New().Flags())
				ctx = appconfig.WithName(ctx, "test-app")
				md := machineDeployment{
					app: &flaps.App{Name: "test-app"}, appConfig: &appconfig.Config{AppName: "test-app", Deploy: &appconfig.Deploy{ReleaseCommand: "true"}},
					apiClient: &mock.Client{GetAppLogsFunc: func(context.Context, string, string, string, string) ([]fly.LogEntry, string, error) {
						return []fly.LogEntry{{Timestamp: "2026-01-01T00:00:00Z", Message: "Main child exited normally"}}, "", nil
					}},
					flapsClient: client, io: ios, colorize: ios.ColorScheme(), img: "example:tag",
					machineSet: machine.NewMachineSet(client, ios, "test-app", nil, false), releaseCommandMachine: machine.NewMachineSet(client, ios, "test-app", nil, false),
					releaseId: "fixture", waitTimeout: DefaultWaitTimeout, defaultWait: tc.name != "explicit five minutes", releaseCmdTimeout: time.Second,
				}
				command := "release"
				if tc.name == "seed" {
					command = "seed"
				}
				err = md.runReleaseCommand(ctx, command)
				if tc.wantErr == "" {
					require.NoError(t, err)
					require.Equal(t, 1, exits)
				} else {
					require.ErrorContains(t, err, tc.wantErr)
				}
				if tc.name == "canceled" {
					require.ErrorIs(t, err, context.Canceled)
				}
				require.Equal(t, 1, creates)
				require.Equal(t, tc.extra, extra)
				require.Equal(t, tc.starts, starts)
				require.Equal(t, tc.releases, releases)
				if tc.starts == 0 {
					require.LessOrEqual(t, time.Since(began), 330*time.Second)
				}
			})
		})
	}
}
