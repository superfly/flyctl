package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/iostreams"
)

func TestGroupLaunchLeaseRefreshBeforeExpiry(t *testing.T) {
	for _, path := range []string{"group", "renewed group", "recovered group"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ios, _, _, _ := iostreams.Test()
				ctx, cleanup := statuslogger.SingleLine(iostreams.NewContext(t.Context(), ios), false)
				defer cleanup(false)
				time.Sleep(900 * time.Millisecond)
				var m fly.Machine
				// A grant at .900 lasts 12.1s. Three seconds pass before the
				// refresher starts, and service returns with 600ms left.
				var granted, renewed time.Time
				var released string
				client := &mock.FlapsClient{
					LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
						require.Equal(t, 13, input.LeaseTTL)
						m = fly.Machine{ID: "m", Name: input.Name, Config: input.Config, InstanceID: "v", Version: "v", State: "started", HostStatus: fly.HostStatusOk}
						switch path {
						case "recovered group":
							time.Sleep(14 * time.Second) // The original grant has expired.

							return nil, io.ErrUnexpectedEOF
						case "renewed group":
							time.Sleep(8 * time.Second) // Force a synchronous renewal.
						default:
							granted = time.Now()
							time.Sleep(3 * time.Second)
						}
						m.LeaseNonce = "owned"

						return &m, nil
					},
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { return []*fly.Machine{&m}, nil },
					GetFunc:  func(context.Context, string, string) (*fly.Machine, error) { return &m, nil },
					RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
						if granted.IsZero() {
							granted = time.Now()
							time.Sleep(3 * time.Second)
						} else if time.Since(granted) < 11500*time.Millisecond {
							return nil, io.ErrUnexpectedEOF
						} else if nonce == "owned" {
							renewed = time.Now()
						}

						return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "owned", Version: "v", ExpiresAt: granted.Add(13 * time.Second).Unix()}}, nil
					},
					ReleaseLeaseFunc: func(_ context.Context, _, _, nonce string) error {
						released = nonce

						return nil
					},
				}
				md := &machineDeployment{
					app: &flaps.App{Name: "acme"}, appConfig: &appconfig.Config{AppName: "acme"},
					img: "example.invalid/app:fixture", io: ios, colorize: ios.ColorScheme(), flapsClient: client,
					waitTimeout: time.Minute, leaseTimeout: time.Minute,
				}
				lm, err := md.createGroupMachine(ctx, "app")
				require.NoError(t, err)
				time.Sleep(time.Until(granted.Add(13 * time.Second).Truncate(time.Second)))
				lm.stopRefresh()
				require.NoError(t, releaseGroupLease(ctx, lm))
				synctest.Wait()
				require.Equal(t, "owned", released)
				require.False(t, renewed.IsZero(), "missed the recovery before the launch lease expired")
				require.True(t, renewed.Before(granted.Add(13*time.Second).Truncate(time.Second)))
			})
		})
	}
}

func TestLeaseAge(t *testing.T) {
	// Five seconds of cutover plus a 26s clock correction looks like a
	// 26s suspend to wall and monotonic clocks. Only uptime separates them.
	for _, tc := range []struct {
		name                   string
		wall, start, end, want time.Duration
	}{
		{"clock corrected forward", 31, 100, 105, 5},
		{"clock corrected backward", -21, 100, 105, 5},
		{"slept", 31, 100, 131, 31},
		{"slept with clock corrected backward", 5, 100, 131, 31},
		{"coarse counter", 5, 100, 104, 5},
		{"missing first reading", 31, 0, 105, 31},
		{"missing last reading", 31, 100, 0, 31},
		{"counter went backward", 31, 100, 90, 31},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := leaseAge(5*time.Second, tc.wall*time.Second, tc.start*time.Second, tc.end*time.Second)
			require.Equal(t, tc.want*time.Second, got)
		})
	}
}

func TestLaunchRenewalCountsSleep(t *testing.T) {
	// Sleep and a backward correction can cancel out on the wall clock.
	// Only sleep during the renewal consumes the new grant's lifetime.
	start := leaseInstant{local: time.Now(), uptime: time.Minute}
	wake := leaseInstant{local: start.local, uptime: start.uptime + 26*time.Second}
	clock := launchLeaseClock{sent: start, host: start.local.Truncate(time.Second), initial: true}

	deadline, verify := clock.deadline(wake, wake, clock.host.Add(39*time.Second))
	require.False(t, verify)
	require.Equal(t, 12*time.Second, deadline.Sub(wake.local))

	deadline, verify = clock.deadline(start, wake, clock.host.Add(13*time.Second))
	require.False(t, verify)
	require.True(t, deadline.Before(wake.local))
}

func TestRenewalClockDrift(t *testing.T) {
	start := leaseInstant{local: time.Now(), uptime: time.Minute}
	age := time.Minute - 4*time.Millisecond
	received := leaseInstant{local: start.local.Add(age), uptime: start.uptime + age}
	renewing := leaseInstant{local: received.local.Add(-18 * time.Millisecond), uptime: received.uptime - 18*time.Millisecond}
	clock := launchLeaseClock{sent: start, host: time.Unix(100, 0)}
	// Grants at 100.995s and 161.001s look 61s apart on the wire.
	deadline, verify := clock.deadline(renewing, received, time.Unix(174, 0))
	require.False(t, verify)
	require.Equal(t, 12*time.Second-18*time.Millisecond, deadline.Sub(received.local))

	// Another full second cannot be explained by rounding.
	deadline, _ = clock.deadline(renewing, received, time.Unix(175, 0))
	require.True(t, deadline.IsZero())
}

func TestCutoverAfterSleep(t *testing.T) {
	start := leaseInstant{local: time.Now(), uptime: time.Minute}
	// The client slept 9s before the host received the request. Only
	// 2s passed on Go's monotonic clock, but the create took 11s.
	wake := leaseInstant{local: start.local.Add(2 * time.Second), uptime: start.uptime + 11*time.Second}
	require.Equal(t, 11*time.Second, wake.since(start))
	host := time.Unix(100, 0)
	clock := launchLeaseClock{sent: start, host: host.Add(10 * time.Second)}

	// The renewal before DELETE reached the host promptly. Its timestamp
	// gives a tighter bound than the request that spanned sleep.
	clock.record(wake, host.Add(24*time.Second))
	require.Equal(t, wake, clock.sent)
	received := leaseInstant{local: wake.local.Add(2 * time.Second), uptime: wake.uptime + 2*time.Second}
	deadline, verify := clock.deadline(wake, received, host.Add(24*time.Second))
	require.False(t, verify)
	require.Equal(t, 10*time.Second, deadline.Sub(received.local))

	// A request delayed on its way to the host cannot improve that bound.
	clock.record(received, host.Add(30*time.Second))
	require.Equal(t, wake, clock.sent)
}

func TestSlowLaunchRenewal(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	for _, tc := range []struct {
		name                   string
		skew, placement, delay time.Duration
		ttl                    int64
		status                 int
		wantErr                string
	}{
		{"fast client", 26 * time.Second, 5 * time.Second, time.Second, 13, 201, ""},
		{"retry", 26 * time.Second, 5 * time.Second, time.Second, 13, 201, ""},
		{"slow client, expired", -26 * time.Second, 0, 0, 0, 201, "lease expired"},
		{"short grant", 26 * time.Second, 0, 0, 1, 201, "lease expired"},
		{"late placement", 26 * time.Second, 14 * time.Second, time.Second, 13, 201, ""},
		{"placement longer than skew", 26 * time.Second, 30 * time.Second, time.Second, 13, 201, ""},
		{"stopped", 26 * time.Second, 5 * time.Second, time.Second, 13, 201, ""},
		{"one second left", 26 * time.Second, 0, 11 * time.Second, 13, 201, "lease expired"},
		{"expired during placement check", 26 * time.Second, 14 * time.Second, time.Second, 13, 201, "verify renewed lease"},
		{"shortened during placement check", 26 * time.Second, 14 * time.Second, time.Second, 13, 201, "lease or version changed"},
		{"slow placement", -2 * time.Second, 14 * time.Second, 0, 13, 201, ""},
		{"redirect", 26 * time.Second, 0, 0, 13, 302, "unexpected status 302"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				hostNow := func() time.Time { return time.Now().Add(-tc.skew) }
				creates, renewals := 0, 0
				var granted fly.MachineLease
				var renewing time.Time
				client, err := flapsutil.NewClientWithOptions(ctx, flaps.NewClientOpts{
					Tokens: tokens.Parse("test-token"),
					Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
						if req.Method == http.MethodGet {
							require.True(t, strings.HasSuffix(req.URL.Path, "/machines/m/lease"))
							require.GreaterOrEqual(t, tc.placement, 14*time.Second)
							time.Sleep(time.Second)
							if tc.name == "expired during placement check" {
								r := machineResponse(req, `{"error":"lease not found"}`)
								r.StatusCode = http.StatusNotFound
								return r, nil
							}
							if tc.name == "shortened during placement check" {
								granted.Data.ExpiresAt--
							}
							b, err := json.Marshal(granted)

							return machineResponse(req, string(b)), err
						}
						require.Equal(t, http.MethodPost, req.Method)
						if strings.HasSuffix(req.URL.Path, "/machines") {
							creates++
							time.Sleep(tc.placement)
							m := fly.Machine{ID: "m", Version: "v", LeaseNonce: "owned", CreatedAt: hostNow().UTC().Format(time.RFC3339)}
							time.Sleep(max(0, 5*time.Second-tc.placement))
							b, err := json.Marshal(m)

							return machineResponse(req, string(b)), err
						}
						renewals++
						if renewals == 1 {
							renewing = time.Now()
							if tc.name == "retry" {
								time.Sleep(4 * time.Second)

								return nil, io.ErrUnexpectedEOF
							}
						}
						require.Equal(t, "13", req.URL.Query().Get("ttl"))
						require.Equal(t, []string{"owned"}, req.Header[flaps.NonceHeader])
						granted = fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "owned", Version: "v", ExpiresAt: hostNow().Unix() + tc.ttl}}
						b, err := json.Marshal(granted)
						time.Sleep(tc.delay)
						r := machineResponse(req, string(b))
						r.StatusCode = tc.status
						if tc.status == 302 {
							r.Header.Set("Location", "/old-lease")
						}

						return r, err
					}),
				})
				require.NoError(t, err)
				md := &machineDeployment{app: &flaps.App{Name: "acme"}, flapsClient: client}
				m, recovered, err := md.launchGroupMachine(ctx, fly.LaunchMachineInput{
					Name: "new", SkipLaunch: tc.name == "stopped", LeaseTTL: 13, Config: &fly.MachineConfig{Metadata: map[string]string{}},
				})
				require.Equal(t, 1, creates)
				if tc.name == "retry" {
					require.Equal(t, 2, renewals)
				} else {
					require.Equal(t, 1, renewals)
				}
				require.False(t, recovered)
				require.Equal(t, "owned", m.LeaseNonce)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				require.Greater(t, time.Until(m.expiresAt), time.Second)
				require.LessOrEqual(t, time.Until(m.expiresAt), 12*time.Second-time.Since(renewing))
			})
		})
	}
}

// A slow failed renewal and backoff precede the successful request.
// The next delayed response still has 9.5s left on its own grant.
func delayedLaunchRenewal(attempt int, nonce, version string, delayReply bool) (*fly.MachineLease, error) {
	switch attempt {
	case 1:
		time.Sleep(4 * time.Second)

		return nil, io.ErrUnexpectedEOF
	case 2:
		time.Sleep(3500 * time.Millisecond)
	}
	expiry := time.Now().Unix() + 13
	if delayReply {
		time.Sleep(3500 * time.Millisecond)
	}

	return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce, Version: version, ExpiresAt: expiry}}, nil
}

func TestGroupLaunchOutcome(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	for _, tc := range []string{
		"delayed", "slow start", "slow confirmation", "stalled confirmation", "lost", "launch timeout", "fast", "absent", "duplicate", "other attempt", "changed version",
		"wrong release", "failed", "clone", "unreachable", "cancel", "rejected", "unavailable",
		"legacy list", "legacy get", "legacy changed", "conflicting version", "missing version",
		"transient list", "transient get", "changed after retry", "read timeout", "forbidden list", "forbidden get",
		"cancel during grant", "cancel under lease", "canary cancel under lease", "canary cancel lease denied", "canary short grant", "canary expired grant",
		"get replica lag", "canary lease replica lag", "lease confirmation replica lag", "missing app",
		"standby", "standby starting", "ordinary stopped", "host pending", "host unknown", "stopped under lease", "changed under lease", "lease read transient", "slow create", "lease conflict", "lease changed", "lease refused", "release failed",
		"canary lease transient", "canary lease timeout", "canary lease lost response", "canary lease stalled", "canary lease changed after retry",
		"canary lease unavailable", "canary lease denied", "canary lease precondition", "canary renewal transient",
		"canary removal slow", "canary removal recovered", "canary removal missing", "canary removal stuck", "canary removal canceled",
		"canary removal changed", "canary removal other attempt", "canary removal unreachable", "canary removal hook", "canary removal stalled read",
		"canary removal clone", "canary removal missing marker", "canary removal conflicting version", "canary removal stopped",
		"canary removal legacy", "canary removal legacy changed", "canary removal missing instance",
		"canary skew", "canary skew expired", "canary launch retry", "canary delayed", "canary gateway", "canary rejected", "canary sibling rejection", "canary clone", "canary marker", "canary cleanup error", "canary failed check", "canary canceled", "canary failed", "canary lost lease", "canary expired lease", "canary pending", "canary slow start", "canary changed under lease",
	} {
		t.Run(tc, func(t *testing.T) {
			run := func(t *testing.T) {
				ios, _, _, _ := iostreams.Test()
				ctx, cancel := context.WithCancelCause(iostreams.NewContext(t.Context(), ios))
				defer cancel(nil)
				var m fly.Machine
				posts, lists, gets := 0, 0, 0
				grants, releases, destroys, renewals := 0, 0, 0, 0
				canary := strings.HasPrefix(tc, "canary ")
				slowRemoval := strings.HasPrefix(tc, "canary removal ")
				var removing time.Time
				var deleteBudget time.Duration
				var confirmations int
				var heldUntil, launchedAt time.Time
				nonce := "owned"
				lease := func() *fly.MachineLease {
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce, Version: "v", ExpiresAt: time.Now().Add(13 * time.Second).Unix()}}
				}
				client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					reply := func(v any) (*http.Response, error) {
						b, err := json.Marshal(v)
						return machineResponse(req, string(b)), err
					}
					fail := func(status int) (*http.Response, error) {
						body := `{"error":"request failed"}`
						if status == http.StatusNotFound {
							body = `{"error":"machine not found"}`
						}
						if status == http.StatusForbidden {
							body = `{"error":"denied: unexpected EOF"}`
						}
						resp := machineResponse(req, body)
						resp.StatusCode = status

						return resp, nil
					}
					switch {
					case strings.HasSuffix(req.URL.Path, "/machines/m/lease"):
						switch req.Method {
						case "GET":
							require.True(t, strings.HasPrefix(tc, "canary skew"))
							require.Equal(t, 1, renewals)
							live := lease()
							live.Data.ExpiresAt -= 26

							return reply(live)
						case "POST":
							if values := req.Header[flaps.NonceHeader]; len(values) == 1 && values[0] == nonce {
								if tc == "canary launch retry" && req.URL.Query().Get("ttl") == "60" {
									// A background refresh can overlap cleanup.
									background := lease()
									background.Data.ExpiresAt = time.Now().Unix() + 60

									return reply(background)
								}
								renewals++
								if tc == "canary launch retry" {
									grant, err := delayedLaunchRenewal(renewals, nonce, "v", renewals == 3)
									if err != nil {
										return nil, err
									}

									return reply(grant)
								}
								if tc == "canary renewal transient" && renewals == 2 {
									return fail(503)
								}
								live := lease()
								if strings.HasPrefix(tc, "canary skew") {
									live.Data.ExpiresAt -= 26
									if tc == "canary skew expired" && renewals == 2 {
										live.Data.ExpiresAt -= 13
									}
								}
								if tc == "canary lost lease" {
									live.Data.Nonce = "someone-else"
								}
								if tc == "canary expired lease" {
									live.Data.ExpiresAt = time.Now().Unix()
								}

								return reply(live)
							}
							grants++
							require.Equal(t, []string{""}, req.Header[flaps.NonceHeader])
							switch tc {
							case "canary lease lost response", "canary lease stalled":
								if grants == 1 {
									// The server committed a lease whose nonce was never returned.
									ttl, err := strconv.Atoi(req.URL.Query().Get("ttl"))
									require.NoError(t, err)
									heldUntil = time.Now().Add(time.Duration(ttl) * time.Second)
									if tc == "canary lease stalled" {
										<-req.Context().Done()
										return nil, req.Context().Err()
									}

									return nil, io.ErrUnexpectedEOF
								}
							case "canary lease transient", "canary lease changed after retry":
								if grants == 1 {
									return fail(503)
								}
							case "canary lease replica lag":
								if grants == 1 {
									return fail(404)
								}
							case "canary lease timeout":
								if grants == 1 {
									return nil, &net.DNSError{IsTimeout: true}
								}
							case "canary cancel lease denied":
								cancel(nil)
								return fail(403)
							case "canary lease unavailable":
								return fail(503)
							case "canary lease precondition":
								return fail(412)
							}
							if time.Now().Before(heldUntil) || (tc == "lease conflict" && grants == 1) {
								resp := machineResponse(req, "{\"error\":\"lease currently held\"}")
								resp.StatusCode = 409
								return resp, nil
							}
							if tc == "lease refused" || tc == "canary lease denied" {
								return fail(403)
							}
							if tc == "canary short grant" {
								time.Sleep(950 * time.Millisecond)
							}
							ttl, err := strconv.Atoi(req.URL.Query().Get("ttl"))
							require.NoError(t, err)
							grant := lease()
							grant.Data.ExpiresAt = time.Now().Add(time.Duration(ttl) * time.Second).Unix()
							switch tc {
							case "cancel during grant":
								cancel(nil)
							case "canary short grant":
								// A two-second grant can arrive with less than a second left.
								time.Sleep(100 * time.Millisecond)
							case "canary expired grant":
								grant.Data.ExpiresAt = time.Now().Unix()
							}
							if tc == "lease changed" || tc == "canary lease changed after retry" {
								grant.Data.Version = "v2"
							}

							return reply(grant)
						case "DELETE":
							releases++
							require.Equal(t, []string{nonce}, req.Header[flaps.NonceHeader])
							if tc == "release failed" {
								return fail(403)
							}

							return reply(nil)
						}

						return fail(405)
					case req.Method == "DELETE" && strings.HasSuffix(req.URL.Path, "/machines/m"):
						destroys++
						require.True(t, canary)
						require.NoError(t, req.Context().Err())
						require.Equal(t, []string{nonce}, req.Header[flaps.NonceHeader])
						require.Equal(t, "true", req.URL.Query().Get("kill"))
						if tc == "canary launch retry" {
							deadline, _ := req.Context().Deadline()
							deleteBudget = time.Until(deadline)
						}
						if tc == "canary cleanup error" {
							return fail(403)
						}
						if slowRemoval {
							removing = time.Now()
							<-req.Context().Done()
							require.LessOrEqual(t, time.Since(removing), 10*time.Second)

							return nil, req.Context().Err()
						}

						return reply(nil)
					case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/machines/m/wait"):
						require.Equal(t, "canary failed check", tc)
						cancel(nil)
						return fail(403)
					case req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/machines"):
						posts++
						launchedAt = time.Now()
						var input fly.LaunchMachineInput
						require.NoError(t, json.NewDecoder(req.Body).Decode(&input))
						require.NotEmpty(t, input.Name)
						m = fly.Machine{ID: "m", Name: input.Name, Version: "v", InstanceID: "v", State: "started", HostStatus: fly.HostStatusOk, Config: input.Config}
						if canary {
							require.Equal(t, "true", input.Config.Metadata["fly_canary"])
						}
						if slowRemoval && tc != "canary removal recovered" {
							m.LeaseNonce = nonce
							if tc == "canary removal hook" {
								m.ImageRef.Labels = map[string]string{"fly.pg-manager": "repmgr"}
							}

							return reply(m)
						}
						if tc == "canary gateway" {
							return fail(503)
						}
						if tc == "canary sibling rejection" {
							// net/http can return the errgroup cancellation cause
							// even though this request already committed.
							cancel(&flaps.FlapsError{ResponseStatusCode: http.StatusUnprocessableEntity})
							return nil, context.Cause(req.Context())
						}
						if tc == "canary canceled" {
							cancel(nil)
							return nil, context.Canceled
						}
						if tc == "canary launch retry" {
							time.Sleep(5 * time.Second)
							m.CreatedAt = time.Now().UTC().Format(time.RFC3339)
							m.LeaseNonce = nonce
							return reply(m)
						}
						if tc == "slow create" {
							time.Sleep(3 * time.Second)
							m.LeaseNonce = nonce
							return reply(m)
						}
						if strings.HasPrefix(tc, "canary skew") {
							time.Sleep(14 * time.Second)
							m.CreatedAt = time.Now().Add(-26 * time.Second).UTC().Format(time.RFC3339)
							m.LeaseNonce = nonce
							return reply(m)
						}
						if tc == "canary failed check" {
							m.LeaseNonce = nonce
							return reply(m)
						}
						if tc == "fast" {
							return reply(m)
						}
						if tc == "launch timeout" {
							require.NoError(t, req.Context().Err())
							return nil, context.DeadlineExceeded
						}
						if tc == "lost" {
							return nil, io.ErrUnexpectedEOF
						}
						if tc == "rejected" || tc == "canary rejected" {
							return fail(422)
						}
						if tc == "unavailable" {
							return fail(503)
						}

						return fail(408)
					case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/machines"):
						lists++
						tag := m.Config.Metadata[deployUpdateIDMetadataKey]
						require.NotEmpty(t, tag)
						require.Equal(t, tag, req.URL.Query().Get("metadata."+deployUpdateIDMetadataKey))
						switch {
						case tc == "read timeout" || tc == "transient list" && lists == 2:
							return fail(500)
						case tc == "changed after retry" && lists > 1:
							m.Version, m.InstanceID = "other", "other"
						case tc == "missing app":
							return fail(404)
						case tc == "forbidden list":
							return fail(403)
						case tc == "legacy list" || tc == "legacy changed":
							legacy := m
							legacy.Version = ""
							return reply([]fly.Machine{legacy})
						case tc == "missing version":
							m.Version, m.InstanceID = "", ""
						case tc == "cancel":
							cancel(nil)
							return reply([]fly.Machine{})
						case tc == "absent" || tc == "unavailable" || (tc == "delayed" || tc == "transient list") && lists == 1:
							return reply([]fly.Machine{})
						case tc == "duplicate":
							return reply([]fly.Machine{m, m})
						case tc == "standby":
							m.State = fly.MachineStateCreated
						case tc == "ordinary stopped":
							m.State = fly.MachineStateStopped
						case tc == "canary delayed" && lists == 1:
							return reply([]fly.Machine{})
						case tc == "canary pending" || tc == "canary slow start" || tc == "slow start":
							m.State = "starting"
						case tc == "canary failed":
							m.State = "failed"
						case tc == "canary marker":
							delete(m.Config.Metadata, "fly_canary")
						case tc == "clone" || tc == "canary clone":
							m.Name = "cloned-machine"
						case tc == "other attempt":
							m.Config.Metadata[deployUpdateIDMetadataKey] = "other"
						case tc == "failed":
							m.State = "failed"
						case tc == "delayed":
							m.State = fly.MachineStateCreated
						}

						return reply([]fly.Machine{m})
					case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/machines/m"):
						gets++
						if !removing.IsZero() {
							confirmations++
							m.State = fly.MachineStateDestroyed
							switch tc {
							case "canary removal slow", "canary removal recovered", "canary removal legacy":
								if tc == "canary removal legacy" {
									m.Version = ""
								}
								if time.Since(removing) < 18*time.Second {
									m.State = fly.MachineStateDestroying
								}
							case "canary removal missing":
								return fail(404)
							case "canary removal stuck":
								m.State = fly.MachineStateDestroying
							case "canary removal canceled":
								cancel(nil)
							case "canary removal changed":
								m.Version, m.InstanceID = "v2", "v2"
							case "canary removal conflicting version":
								m.Version = "other"
							case "canary removal legacy changed":
								m.Version, m.InstanceID = "", "v2"
							case "canary removal missing instance":
								m.InstanceID = ""
							case "canary removal clone":
								m.ID = "other"
							case "canary removal stopped":
								m.State = fly.MachineStateStopped
							case "canary removal missing marker":
								delete(m.Config.Metadata, "fly_canary")
							case "canary removal other attempt":
								m.Config.Metadata[deployUpdateIDMetadataKey] = "other"
							case "canary removal unreachable":
								m.HostStatus = fly.HostStatusUnreachable
							case "canary removal stalled read":
								<-req.Context().Done()
								return nil, req.Context().Err()
							}

							return reply(m)
						}
						switch tc {
						case "cancel under lease", "canary cancel under lease":
							if gets == 2 {
								cancel(nil)
								m.State = "starting"
								if !canary {
									return nil, req.Context().Err()
								}
							}
						case "delayed":
							if gets == 2 {
								m.State = fly.MachineStateStarted
							}
						case "standby":
							if gets == 2 {
								m.State = fly.MachineStateStopped
							}
						case "slow confirmation", "stalled confirmation":
							if gets == 2 {
								if tc == "stalled confirmation" {
									<-req.Context().Done()
									return nil, req.Context().Err()
								}
								time.Sleep(11 * time.Second)
							}
						case "get replica lag":
							if gets == 1 {
								return fail(404)
							}
						case "lease confirmation replica lag":
							if gets == 2 {
								return fail(404)
							}
						case "canary slow start", "slow start":
							if time.Since(launchedAt) >= 65*time.Second {
								m.State = fly.MachineStateStarted
							}
						case "stopped under lease":
							if grants > 0 {
								m.State = fly.MachineStateStopped
							}
						case "changed under lease", "canary changed under lease":
							if grants > 0 {
								m.Version, m.InstanceID = "other", "other"
							}
						case "lease read transient":
							if gets == 2 {
								return fail(500)
							}
						case "legacy get":
							m.Version = ""
						case "legacy changed":
							m.Version, m.InstanceID = "", "other"
						case "conflicting version":
							m.Version = "other"
						case "transient get", "changed after retry":
							if gets == 1 {
								return fail(429)
							}
						case "forbidden get":
							return fail(403)
						case "changed version":
							m.Version = "other"
							m.InstanceID = "other"
						case "wrong release":
							m.Config.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId] = "other"
						case "host pending":
							if gets == 1 {
								pending := m
								pending.HostStatus = fly.HostStatusUnknown
								return reply(pending)
							}
						case "host unknown":
							m.HostStatus = fly.HostStatusUnknown
						case "unreachable":
							m.HostStatus = fly.HostStatusUnreachable
						}
						m.LeaseNonce = "not-ours"

						return reply(m)
					default:
						t.Fatalf("unexpected %s %s", req.Method, req.URL)
						return nil, nil
					}
				})})
				require.NoError(t, err)
				md := &machineDeployment{app: &flaps.App{Name: "acme"}, appConfig: &appconfig.Config{AppName: "acme"}, img: "example.invalid/app:fixture", io: ios, colorize: ios.ColorScheme(), strategy: "immediate", releaseId: "release", flapsClient: client, waitTimeout: 5 * time.Second}
				if tc == "canary launch retry" {
					md.leaseTimeout, md.waitTimeout = time.Minute, time.Minute
				}
				if slowRemoval || strings.HasPrefix(tc, "canary skew") || tc == "canary slow start" || tc == "slow start" || strings.HasSuffix(tc, " confirmation") {
					md.waitTimeout = DefaultWaitTimeout
				}
				start := time.Now()
				if strings.HasPrefix(tc, "standby") {
					input, buildErr := md.launchInputForLaunch("app", nil)
					require.NoError(t, buildErr)
					input.SkipLaunch = true
					input.LeaseTTL = 2
					var got *groupLaunch
					got, _, err = md.launchGroupMachine(ctx, *input)
					if err == nil {
						require.Equal(t, fly.MachineStateStopped, got.State)
						require.Equal(t, nonce, got.LeaseNonce)
					}
				} else if canary {
					md.strategy = "canary"
					md.machineSet = machine.NewMachineSet(client, ios, md.app.Name, nil, false)
					md.skipSmokeChecks = true
					md.skipHealthChecks = tc != "canary failed check"
					err = md.deployCanaryMachines(flapsutil.NewContextWithClient(ctx, client))
				} else {
					err = md.deployCreateMachinesForGroups(ctx, ProcessGroupsDiff{groupsNeedingMachines: map[string]bool{"app": true}})
				}
				require.Equal(t, 1, posts)
				if slowRemoval {
					require.Equal(t, 1, renewals)
					require.Equal(t, 1, destroys)
					require.LessOrEqual(t, time.Since(start), 25*time.Second)
					if tc == "canary removal recovered" {
						require.Equal(t, 1, grants)
					} else {
						require.Zero(t, grants)
					}
					switch tc {
					case "canary removal slow", "canary removal recovered", "canary removal legacy":
						require.NoError(t, err)
						require.GreaterOrEqual(t, time.Since(removing), 18*time.Second)
						require.Zero(t, releases)
						require.Greater(t, confirmations, 1)
					default:
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.Equal(t, 1, releases)
						switch tc {
						case "canary removal hook":
							require.Zero(t, confirmations)
						case "canary removal stuck":
							require.Equal(t, 5, confirmations)
						default:
							require.Equal(t, 1, confirmations)
						}
					}

					return
				}
				require.LessOrEqual(t, time.Since(start), md.waitTimeout)
				switch tc {
				case "standby":
					require.NoError(t, err)
					require.Equal(t, 2, gets)
				case "cancel during grant", "cancel under lease", "canary cancel under lease":
					require.ErrorIs(t, err, context.Canceled)
					require.Zero(t, time.Since(start))
					if canary {
						require.Equal(t, 1, destroys)
					} else {
						require.Equal(t, 1, releases)
						require.Zero(t, destroys)
					}
				case "canary cancel lease denied":
					require.ErrorIs(t, err, context.Canceled)
					require.ErrorContains(t, err, "Machine m")
					require.Zero(t, destroys+releases)
				case "canary short grant":
					require.NoError(t, err)
					require.Equal(t, 2, renewals)
					require.Equal(t, 1, destroys)
				case "canary expired grant":
					require.Error(t, err)
					require.Zero(t, renewals+destroys)
					require.Equal(t, 1, releases)
				case "canary lease transient", "canary lease timeout", "canary lease lost response", "canary lease stalled", "canary renewal transient", "canary lease replica lag":
					require.NoError(t, err)
					require.Equal(t, 1, destroys)
					require.Zero(t, releases)
					if tc == "canary renewal transient" {
						require.Equal(t, 3, renewals)
					} else {
						require.GreaterOrEqual(t, grants, 2)
						require.False(t, time.Now().Before(heldUntil))
					}
				case "canary lease unavailable":
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Equal(t, md.waitTimeout, time.Since(start))
					require.Greater(t, grants, 1)
					require.Zero(t, destroys+releases)
				case "canary lease denied", "canary lease precondition":
					require.Error(t, err)
					require.Equal(t, 1, grants)
					require.Zero(t, destroys+releases)
				case "canary lease changed after retry":
					require.Error(t, err)
					require.Equal(t, 2, grants)
					require.Equal(t, 1, releases)
					require.Zero(t, destroys)
				case "canary slow start", "slow start":
					require.NoError(t, err)
					require.Greater(t, time.Since(start), time.Minute)
					require.GreaterOrEqual(t, renewals, 2)
					if canary {
						require.Equal(t, 1, destroys)
					} else {
						require.Equal(t, 1, releases)
					}
				case "canary launch retry":
					require.NoError(t, err)
					// Allow for both 3.5s delays, rounding and the safety margin.
					require.Equal(t, 4*time.Second, deleteBudget)
					require.Equal(t, 3, renewals)
					require.Equal(t, 1, destroys)
					require.Zero(t, releases)
				case "canary skew":
					require.NoError(t, err)
					require.Equal(t, 2, renewals)
					require.Equal(t, 1, destroys)
					require.Zero(t, releases)
				case "canary skew expired":
					require.ErrorContains(t, err, "could not verify lease before removing canary")
					require.Equal(t, 2, renewals)
					require.Zero(t, destroys)
					require.Equal(t, 1, releases)
				case "canary delayed", "canary gateway":
					require.NoError(t, err)
					require.Equal(t, 1, destroys)
					require.Equal(t, 1, grants)
					require.Zero(t, releases)
				case "canary cleanup error", "canary failed check", "canary canceled", "canary sibling rejection", "canary failed", "canary pending":
					require.Error(t, err)
					require.Equal(t, 1, destroys)
					if tc == "canary canceled" || tc == "canary sibling rejection" {
						require.ErrorIs(t, err, context.Canceled)
					}
				case "canary clone", "canary marker", "canary lost lease", "canary expired lease", "canary changed under lease":
					require.Error(t, err)
					require.Zero(t, destroys)
				case "slow confirmation", "stalled confirmation":
					require.NoError(t, err)
					require.Less(t, time.Since(start), DefaultLeaseTtl)
					require.Equal(t, 1, renewals)
					require.Equal(t, 1, releases)
				case "slow create":
					require.NoError(t, err)
					require.Equal(t, 1, renewals)
					require.Equal(t, 1, releases)
				case "host pending", "lease conflict", "lease read transient", "lease confirmation replica lag":
					require.NoError(t, err)
					require.Equal(t, 1, releases)
					if tc == "lease conflict" {
						require.Equal(t, 2, grants)
					} else {
						require.GreaterOrEqual(t, gets, 2)
					}
				case "host unknown":
					require.Error(t, err)
					require.Greater(t, gets, 1)
					require.Equal(t, md.waitTimeout, time.Since(start))
				case "unreachable":
					require.Error(t, err)
					require.Equal(t, 1, gets)
				case "lease changed", "release failed", "stopped under lease", "changed under lease":
					require.Error(t, err)
					require.Equal(t, 1, releases)
				case "lease refused":
					require.Error(t, err)
					require.Zero(t, releases)
				case "fast":
					require.NoError(t, err)
					require.Zero(t, lists)
				case "delayed", "lost", "launch timeout", "legacy list", "legacy get", "transient list":
					require.NoError(t, err)
					require.Equal(t, 2, gets)
					require.Equal(t, 1, grants)
					require.Equal(t, 1, releases)
					switch tc {
					case "delayed":
						require.Equal(t, 2, lists)
					case "transient list":
						require.Equal(t, 3, lists)
					}
				case "transient get", "get replica lag":
					require.NoError(t, err)
					require.Equal(t, 3, gets)
					require.Equal(t, 2, lists)
				case "changed after retry":
					require.Error(t, err)
					require.Equal(t, 2, lists)
					require.Equal(t, 1, gets)
				case "read timeout":
					require.Error(t, err)
					require.Equal(t, md.waitTimeout, time.Since(start))
					require.Greater(t, lists, 1)
					require.LessOrEqual(t, lists, 6)
				case "forbidden list", "forbidden get", "missing app":
					require.Error(t, err)
					require.Equal(t, 1, lists)
					require.Zero(t, time.Since(start))
				case "cancel":
					require.ErrorIs(t, err, context.Canceled)
					require.Equal(t, 1, lists)
				case "rejected", "canary rejected":
					require.Error(t, err)
					require.Zero(t, lists)
				default:
					require.Error(t, err)
					if tc == "absent" {
						require.Greater(t, lists, 1)
					}
				}
			}
			if tc == "canary failed check" {
				// The real state waiter registers process signal handlers.
				run(t)
			} else {
				synctest.Test(t, run)
			}
		})
	}
}

// A cleanup failure after a successful create must not skip the next group.
func TestDirectGroupReleaseWarning(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	var created, released []string
	client := &mock.FlapsClient{
		LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
			id := input.Config.ProcessGroup()
			created = append(created, id)

			return &fly.Machine{ID: id, Config: input.Config, LeaseNonce: "owned"}, nil
		},
		ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
			require.Equal(t, "owned", nonce)
			released = append(released, id)
			if id == "web" {
				return io.ErrUnexpectedEOF
			}

			return nil
		},
	}
	md := &machineDeployment{
		app: &flaps.App{Name: "acme"}, appConfig: &appconfig.Config{AppName: "acme", Processes: map[string]string{"web": "web", "worker": "worker"}},
		img: "example.invalid/app:fixture", io: ios, colorize: ios.ColorScheme(), strategy: "immediate", flapsClient: client, waitTimeout: time.Minute,
	}
	err := md.deployCreateMachinesForGroups(iostreams.NewContext(t.Context(), ios), ProcessGroupsDiff{groupsNeedingMachines: map[string]bool{"web": true, "worker": true}})
	require.NoError(t, err)
	require.Equal(t, []string{"web", "worker"}, created)
	require.Equal(t, created, released)
}

// Web's HTTP check needs worker, which sorts after web.
func TestDeployNewProcessGroups(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		first, ha, mounted                    bool
		unhealthy, rejectWorker, cancelWorker bool
		wantErr                               string
	}{
		{name: "first deploy", first: true, ha: true},
		{name: "adding selected groups without HA"},
		{name: "mounted web", ha: true, mounted: true},
		{name: "failed check", ha: true, unhealthy: true, wantErr: "timeout reached waiting for health checks"},
		{name: "later launch rejected", rejectWorker: true, wantErr: "worker rejected"},
		{name: "canceled after launch", cancelWorker: true, wantErr: "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ctx, cancel := context.WithCancel(iostreams.NewContext(t.Context(), ios))
			defer cancel()
			cfg := &appconfig.Config{
				AppName: "acme", PrimaryRegion: "ord",
				Processes: map[string]string{"web": "serve", "worker": "consume"},
				HTTPService: &appconfig.HTTPService{
					InternalPort: 8080, Processes: []string{"web"},
					HTTPChecks: []*appconfig.ServiceHTTPCheck{{HTTPPath: fly.StringPointer("/ready")}},
				},
			}
			if tc.mounted {
				cfg.Mounts = []appconfig.Mount{{Source: "data", Destination: "/data", Processes: []string{"web"}}}
			}
			machines := map[string]*fly.Machine{}
			var created, released, waited []string
			client := &mock.FlapsClient{
				LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
					id := in.Config.ProcessGroup()
					if id == "worker" {
						if tc.rejectWorker {
							return nil, errors.New("worker rejected")
						}
						if tc.cancelWorker {
							cancel()
						}
					} else if machines[id] != nil {
						id += "-ha"
					}
					created = append(created, id)
					m := &fly.Machine{ID: id, InstanceID: "v1", Version: "v1", Config: in.Config,
						State: fly.MachineStateStarted, HostStatus: fly.HostStatusOk, LeaseNonce: "lease-" + id}
					machines[id] = m

					return m, nil
				},
				WaitFunc: func(_ context.Context, _, id string, _ ...flaps.WaitOption) error {
					waited = append(waited, id)
					return nil
				},
				GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
					m := *machines[id]
					if m.Config.ProcessGroup() == "web" {
						status := fly.Passing
						if machines["worker"] == nil || tc.unhealthy {
							status = fly.Critical
						}
						m.Checks = []*fly.MachineCheckStatus{{Name: "servicecheck-00-http-8080", Status: status}}
					}

					return &m, nil
				},
				RefreshLeaseFunc: func(_ context.Context, _, _ string, _ *int, nonce string) (*fly.MachineLease, error) {
					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce, Version: "v1", ExpiresAt: time.Now().Add(time.Minute).Unix()}}, nil
				},
				ReleaseLeaseFunc: func(ctx context.Context, _, id, nonce string) error {
					require.NoError(t, ctx.Err())
					require.Equal(t, "lease-"+id, nonce)
					released = append(released, id)
					return nil
				},
			}
			md := &machineDeployment{
				app: &flaps.App{Name: cfg.AppName}, appConfig: cfg, img: "example.invalid/app:v1",
				io: ios, colorize: ios.ColorScheme(), strategy: "rolling", flapsClient: client,
				waitTimeout: time.Second, skipReleaseCommand: true, skipSmokeChecks: true,
				isFirstDeploy: tc.first, increasedAvailability: tc.ha,
				machineSet: machine.NewMachineSet(client, ios, cfg.AppName, nil, false),
			}
			if !tc.first {
				cfg.Processes["other"] = "other"
				md.processGroups = map[string]bool{"web": true, "worker": true}
			}
			md.listenAddressChecked.Store("web", struct{}{})
			err := md.deployMachinesApp(ctx)
			want := []string{"web", "worker"}
			if tc.rejectWorker {
				want = []string{"web"}
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				if tc.ha && !tc.mounted {
					want = append(want, "web-ha")
				}
				require.ElementsMatch(t, want, waited)
			}
			require.Equal(t, want, created)
			require.ElementsMatch(t, created, released)
		})
	}
}
