package deploy

import (
	"context"
	"encoding/json"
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
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/logs"
)

func TestReleaseExitFromRequest(t *testing.T) {
	x := &fly.MachineExitEvent{ExitCode: 7, Signal: -1, GuestSignal: -1}
	req := &fly.MachineRequest{MonitorEvent: &fly.MachineMonitorEvent{ExitEvent: x}}
	exit, err := releaseExitFromRequest(req)
	require.NoError(t, err)
	require.Equal(t, 7, *exit.ExitCode)
	require.Empty(t, exit.abnormalReason())
	req.ExitEvent = &fly.MachineExitEvent{ExitCode: 1}
	_, err = releaseExitFromRequest(req)
	require.ErrorContains(t, err, "conflicting")
	req.MonitorEvent.ExitEvent = nil
	exit, err = releaseExitFromRequest(req)
	require.NoError(t, err)
	require.Equal(t, 1, *exit.ExitCode)
	_, err = releaseExitFromRequest(nil)
	require.Error(t, err)
}

// slowAppClient holds GetApp, the first step of connecting the log stream,
// until the caller gives up.
type slowAppClient struct {
	*mockFlapsClient
	cause error
}

func (c *slowAppClient) GetApp(ctx context.Context, _ string) (*flaps.App, error) {
	<-ctx.Done()
	c.cause = context.Cause(ctx)

	return nil, ctx.Err()
}

func TestReleaseCommandLogStreamTimeoutIsExpected(t *testing.T) {
	previous := natsConnectTimeout
	natsConnectTimeout = 10 * time.Millisecond
	t.Cleanup(func() { natsConnectTimeout = previous })

	// Stop at the launch: only the log stream's time limit matters here.
	client := &slowAppClient{mockFlapsClient: &mockFlapsClient{breakLaunch: true}}
	ios, _, _, _ := iostreams.Test()
	ctx := config.NewContext(iostreams.NewContext(t.Context(), ios), &config.Config{})
	ctx = appconfig.WithName(ctx, "test-app")
	md := machineDeployment{
		app:         &flaps.App{Name: "test-app"},
		appConfig:   &appconfig.Config{AppName: "test-app", Deploy: &appconfig.Deploy{ReleaseCommand: "true"}},
		apiClient:   &mock.Client{},
		flapsClient: client, io: ios, colorize: ios.ColorScheme(), img: "registry.example.invalid/test-app:fixture",
		machineSet:            machine.NewMachineSet(client, ios, "test-app", nil, false),
		releaseCommandMachine: machine.NewMachineSet(client, ios, "test-app", nil, false),
	}

	require.Error(t, md.runReleaseCommand(ctx, "release"))
	require.ErrorIs(t, client.cause, context.DeadlineExceeded)
	require.True(t, flyerr.IsExpected(client.cause))
}

func TestRunReleaseCommandStartTimeout(t *testing.T) {
	const (
		machineID = "release-fixture"
		version   = "release-version"
		machines  = "/v1/apps/test-app/machines"
		timedOut  = "deadline_exceeded: failed to wait for machine to be started"
	)
	for _, tc := range []struct {
		name          string
		logRegion     string
		verbose       bool
		wantLogs      bool
		recovered     bool
		failRenewal   bool
		failWait      bool
		keepLease     bool
		startStatus   int
		startError    string
		startRefusals int
		exit          string
		wantErr       string
		wantExpected  bool
		wantExitRead  int
		wantStarts    int
		wantNoGuest   bool
		missingDigest bool
	}{
		{name: "recovered start survives renewal outage", verbose: true, wantLogs: true, recovered: true, failRenewal: true, exit: `{"exit_code":0}`},
		{name: "accepted Start returns 503", startStatus: 503, startError: "lost response", keepLease: true, wantErr: "lost response"},
		{name: "destroy wait fails after Start", failWait: true, keepLease: true, wantErr: "to finish running"},
		{name: "recovered destroy wait fails after Start", recovered: true, failWait: true, keepLease: true, wantErr: "to finish running"},
		{name: "unresolved release releases its lease", missingDigest: true, exit: `{"exit_code":0}`, wantErr: "cannot verify the release command image"},
		{name: "unresolved recovered release never acquires a lease", recovered: true, missingDigest: true, exit: `{"exit_code":0}`, wantErr: "cannot verify the release command image"},
		{name: "ordinary start", exit: `{"exit_code":0}`},
		{name: "verbose success", verbose: true, exit: `{"exit_code":0}`, wantLogs: true},
		{name: "verbose failure", verbose: true, exit: `{"exit_code":7}`, wantErr: "non-zero status of 7", wantExpected: true, wantLogs: true},
		{name: "out of memory", exit: `{"exit_code":137,"oom_killed":true}`, wantErr: "non-zero status of 137", wantLogs: true},
		{name: "requested stop", exit: `{"exit_code":1,"requested_stop":true}`, wantErr: "non-zero status of 1", wantLogs: true},
		{name: "signal", exit: `{"exit_code":143,"signal":15}`, wantErr: "non-zero status of 143", wantLogs: true},
		{name: "VM failure", exit: `{"exit_code":1,"guest_exit_code":1}`, wantErr: "non-zero status of 1", wantLogs: true},
		{name: "possible signal without signal field", exit: `{"exit_code":139,"signal":-1,"guest_exit_code":0,"guest_signal":-1}`, wantErr: "non-zero status of 139", wantLogs: true},
		{name: "timeout then possible signal", startError: timedOut, exit: `{"exit_code":143,"signal":-1}`, wantErr: "non-zero status of 143", wantExitRead: 1, wantLogs: true},
		{name: "stopped before Start returns with possible signal", startStatus: http.StatusConflict, startError: "aborted: machine exited abruptly", exit: `{"exit_code":137,"signal":-1}`, wantErr: "non-zero status of 137", wantExitRead: 1, wantLogs: true},
		{name: "negative exit status", exit: `{"exit_code":-1}`, wantErr: "non-zero status of -1", wantLogs: true},
		{name: "blank log region does not block release", logRegion: " \t", exit: `{"exit_code":0}`},
		{name: "migration failure then start", startStatus: http.StatusConflict, startError: "aborted: machine can't start at the moment", startRefusals: 1, exit: `{"exit_code":0}`, wantStarts: 2},
		{name: "timeout then exit 0", startError: timedOut, exit: `{"exit_code":0}`, wantExitRead: 1},
		{name: "timeout then exit 7", startError: timedOut, exit: `{"exit_code":7}`, wantErr: "non-zero status of 7", wantExpected: true, wantExitRead: 1, wantLogs: true},
		{name: "stopped before Start returns with exit 7", startStatus: http.StatusConflict, startError: "aborted: machine failed to start, currently stopped", exit: `{"exit_code":7}`, wantErr: "non-zero status of 7", wantExpected: true, wantExitRead: 1, wantLogs: true},
		{name: "zero with OOM", exit: `{"exit_code":0,"oom_killed":true}`, wantErr: "out of memory", wantLogs: true},
		{name: "zero with signal", exit: `{"exit_code":0,"signal":15}`, wantErr: "signal 15", wantLogs: true},
		{name: "zero with VM signal", exit: `{"exit_code":0,"guest_signal":9}`, wantErr: "signal 9", wantLogs: true},
		{name: "zero with requested stop", exit: `{"exit_code":0,"requested_stop":true}`, wantErr: "stop was requested", wantLogs: true},
		{name: "zero with restart", exit: `{"exit_code":0,"restarting":true}`, wantErr: "restarting", wantLogs: true},
		{name: "zero with VM failure", exit: `{"exit_code":0,"guest_exit_code":1}`, wantErr: "VM exited with status 1", wantLogs: true},
		{name: "timeout then zero with OOM", startError: timedOut, exit: `{"exit_code":0,"oom_killed":true}`, wantErr: "out of memory", wantExitRead: 1, wantLogs: true},
		{name: "timeout then exit 7 with VM error", startError: timedOut, exit: `{"exit_code":7,"guest_error":"app output"}`, wantErr: "non-zero status of 7", wantExitRead: 1, wantLogs: true},
		{name: "stopped before Start returns with OOM", startStatus: http.StatusConflict, startError: "aborted: machine failed to start, currently stopped", exit: `{"exit_code":137,"oom_killed":true}`, wantErr: "non-zero status of 137", wantExitRead: 1, wantLogs: true},
		{name: "timeout then zero with machine error", startError: timedOut, exit: `{"exit_code":0,"error":"app output"}`, wantErr: "Machine reported an exit error", wantExitRead: 1, wantLogs: true},
		{name: "destroy wait fails after verified exit 7", startStatus: http.StatusConflict, startError: "aborted: machine exited abruptly", exit: `{"exit_code":7}`, failWait: true, keepLease: true, wantErr: "to finish running", wantExitRead: 1},
		{name: "timeout then exit without a code", startError: timedOut, exit: `{}`, wantErr: "no explicit exit code", wantExitRead: 1},
		{name: "other timeout still aborts", startError: "deadline_exceeded: machine still starting", exit: `{"exit_code":0}`, wantErr: "machine still starting"},
		{name: "recovered create, timeout then exit 0", recovered: true, startError: timedOut, exit: `{"exit_code":0}`, wantExitRead: 1},
		{name: "recovered create, migration failure", recovered: true, startStatus: http.StatusConflict, startError: "aborted: machine can't start at the moment", startRefusals: 1, wantErr: "aborted: machine can't start at the moment", wantStarts: 1, wantNoGuest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu                                      sync.Mutex
				created                                 fly.Machine
				starts, guestStarts, exitRead, releases int
				started                                 bool
			)
			renewed := make(chan struct{}, 1)
			failedRenewal := false
			transport := releaseStartTransport(func(r *http.Request) (*http.Response, error) {
				if tc.failRenewal && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/wait") && r.URL.Query().Get("state") == fly.MachineStateDestroyed {
					select {
					case <-renewed:
					case <-time.After(3 * time.Second):
						return nil, fmt.Errorf("no background renewal after failed refresh")
					}
				}
				mu.Lock()
				defer mu.Unlock()
				status, body := http.StatusOK, ""
				switch r.Method + " " + r.URL.Path {
				case "POST " + machines:
					var input fly.LaunchMachineInput
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						return nil, err
					}
					created = fly.Machine{ID: machineID, InstanceID: version, State: fly.MachineStateStopped, Config: input.Config, Events: []*fly.MachineEvent{
						{ID: "built", Type: "update", Status: "stopped"}, {ID: "created", Type: "launch", Status: "created"}, {ID: "promoted", Type: "promote", Status: "pending", Source: "flyd"}, {ID: "pending", Type: "launch", Status: "pending"},
					}}
					if !tc.missingDigest {
						created.ImageRef.Digest = "sha256:" + strings.Repeat("a", 64)
					}
					if tc.recovered {
						status = http.StatusRequestTimeout
					} else {
						created.LeaseNonce = "lease"
					}
				case "GET " + machines:
					out, err := json.Marshal([]fly.Machine{created})
					require.NoError(t, err)
					body = string(out)
				case "POST " + machines + "/" + machineID + "/lease":
					if tc.failRenewal && starts > 0 {
						require.Equal(t, []string{"lease"}, r.Header[flaps.NonceHeader])
						if !failedRenewal {
							failedRenewal = true
							status = http.StatusServiceUnavailable
							break
						}
						select {
						case renewed <- struct{}{}:
						default:
						}
					}
					body = fmt.Sprintf(`{"status":"success","data":{"nonce":"lease","version":%q,"expires_at":%d}}`, version, time.Now().Add(2*time.Minute).Unix())
				case "DELETE " + machines + "/" + machineID + "/lease":
					releases++
				case "POST " + machines + "/" + machineID + "/start":
					starts++
					body = `{"status":"success","previous_state":"stopped"}`
					if tc.startError != "" && (tc.startRefusals == 0 || starts <= tc.startRefusals) {
						// A timeout can hide an accepted Start. Explicit refusals do not.
						started = tc.startRefusals == 0
						if started {
							guestStarts++
						} else if tc.wantNoGuest {
							created.State = "failed"
							created.Events = append([]*fly.MachineEvent{
								{ID: "failed", Type: "launch", Status: "failed"},
								{ID: "start", Type: "start", Status: "starting"},
							}, created.Events...)
						}
						status = tc.startStatus
						if status == 0 {
							status = http.StatusRequestTimeout
						}
						body = fmt.Sprintf(`{"error":%q}`, tc.startError)
					} else {
						started = true
						guestStarts++
					}
				case "GET " + machines + "/" + machineID + "/wait":
					if tc.failWait && r.URL.Query().Get("state") == fly.MachineStateDestroyed {
						status = http.StatusServiceUnavailable
					}
				case "GET " + machines + "/" + machineID:
					if r.URL.Query().Get("version") != "" {
						exitRead++
					}
					if started {
						body = fmt.Sprintf(`{"id":%q,"instance_id":%q,"state":"destroyed","events":[`+
							`{"id":"exit","type":"exit","status":"stopped","request":{"exit_event":%s}},`+
							`{"id":"start","type":"start","status":"started"},`+
							`{"id":"built","type":"update","status":"stopped"},`+
							`{"id":"created","type":"launch","status":"created"},`+
							`{"id":"pending","type":"launch","status":"pending"}]}`, machineID, version, tc.exit)
					}
				default:
					return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				if body == "" && status == http.StatusOK {
					out, err := json.Marshal(created)
					require.NoError(t, err)
					body = string(out)
				}

				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{Transport: transport})
			require.NoError(t, err)
			ios, _, stdout, stderr := iostreams.Test()
			flags := pflag.NewFlagSet("deploy", pflag.ContinueOnError)
			flags.Bool("verbose", tc.verbose, "")
			ctx := flag.NewContext(config.NewContext(iostreams.NewContext(t.Context(), ios), &config.Config{Region: tc.logRegion}), flags)
			ctx = appconfig.WithName(ctx, "test-app")
			md := machineDeployment{
				app:       &flaps.App{Name: "test-app"},
				appConfig: &appconfig.Config{AppName: "test-app", Deploy: &appconfig.Deploy{ReleaseCommand: "true"}},
				apiClient: &mock.Client{GetAppLogsFunc: func(context.Context, string, string, string, string) ([]fly.LogEntry, string, error) {
					return []fly.LogEntry{
						{Timestamp: "2026-01-01T00:00:00Z", Message: "app output"},
						{Timestamp: "2026-01-01T00:00:01Z", Message: "Main child exited normally"},
						{Timestamp: "2026-01-01T00:00:02Z", Message: "after exit"},
					}, "", nil
				}},
				flapsClient: client, io: ios, colorize: ios.ColorScheme(), img: "registry.example.invalid/test-app:fixture",
				machineSet:            machine.NewMachineSet(client, ios, "test-app", nil, false),
				releaseCommandMachine: machine.NewMachineSet(client, ios, "test-app", nil, false),
				releaseId:             "fixture-release", waitTimeout: 2 * time.Second, releaseCmdTimeout: 2 * time.Second,
			}

			if tc.failWait {
				md.releaseCmdTimeout = 100 * time.Millisecond
			}
			if tc.failRenewal {
				md.leaseTimeout = 10 * time.Minute
			}
			err = md.runReleaseCommand(ctx, "release")
			mu.Lock()
			defer mu.Unlock()
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				require.NotContains(t, err.Error(), "app output")
			}
			// Expected errors stay out of Sentry.
			require.Equal(t, tc.wantExpected, flyerr.IsExpected(err))
			require.NotContains(t, stdout.String(), "app output")
			require.NotContains(t, stderr.String(), "after exit")
			if tc.wantLogs {
				require.Equal(t, 1, strings.Count(stderr.String(), "app output"))
				require.Contains(t, stderr.String(), "2026-01-01T00:00:00Z app output\n")
				require.Contains(t, stderr.String(), "2026-01-01T00:00:01Z Main child exited normally\n")
			} else {
				require.NotContains(t, stderr.String(), "app output")
			}
			if tc.failRenewal {
				require.Contains(t, stderr.String(), "Warning: could not refresh the lease")
			}
			if tc.missingDigest {
				require.Zero(t, starts)
				require.Zero(t, guestStarts)
				if tc.recovered {
					require.Zero(t, releases)
				} else {
					require.Equal(t, 1, releases)
				}

				return
			}
			wantStarts := tc.wantStarts
			if wantStarts == 0 {
				wantStarts = 1
			}
			require.Equal(t, wantStarts, starts)
			wantGuestStarts := 1
			if tc.wantNoGuest {
				wantGuestStarts = 0
			}
			require.Equal(t, wantGuestStarts, guestStarts)
			require.Equal(t, tc.wantExitRead, exitRead)
			if tc.keepLease {
				require.Zero(t, releases)
			}
		})
	}
}

func TestReleaseCommandLogTimeout(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		t.Run(fmt.Sprintf("verbose=%t", verbose), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const ts = "2026-01-01T00:00:00Z"
				const timeout = "timeout waiting for release command logs\n"
				page := make([]fly.LogEntry, 105)
				lines := make([]string, len(page))
				for i := range page {
					page[i] = fly.LogEntry{Timestamp: ts, Message: fmt.Sprintf("line %d", i)}
					lines[i] = fmt.Sprintf("%s line %d\n", ts, i)
				}
				ios, _, _, stderr := iostreams.Test()
				md := machineDeployment{io: ios, colorize: ios.ColorScheme()}
				late := make(chan struct{})
				client := &mock.Client{GetAppLogsFunc: func(_ context.Context, _, token, _, _ string) ([]fly.LogEntry, string, error) {
					if token != "" {
						// A request can finish after the log wait timed out.
						<-late

						return []fly.LogEntry{{Timestamp: ts, Message: "too late"}}, "", nil
					}

					return page, "next", nil
				}}
				wait, stop := md.streamReleaseCommandLogs(t.Context(), logs.NewPollingStream(client), &logs.LogOptions{}, verbose)
				defer stop()
				synctest.Wait()
				want := timeout + strings.Join(lines[5:], "")
				if verbose {
					// All lines should already be visible before we start waiting.
					require.Equal(t, strings.Join(lines, ""), stderr.String())
					want = strings.Join(lines, "") + timeout
				} else {
					require.Empty(t, stderr.String())
				}
				start := time.Now()
				wait()
				require.Equal(t, 20*time.Second, time.Since(start))
				close(late)
				synctest.Wait()

				require.Equal(t, want, stderr.String())
			})
		})
	}
}
