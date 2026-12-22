package machine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const startRateLimit = "resource_exhausted: rate limit exceeded"

func TestRateLimitedStart(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		first, second               int
		firstMessage, secondMessage string
		wait                        bool
		want                        []string
		wantError                   string
	}{
		{"retry and wait", 429, 200, startRateLimit, "", true, []string{"start", "start", "wait"}, ""},
		{"unconfirmed retry", 429, 503, startRateLimit, "unavailable", false, []string{"start", "start"}, "unavailable"},
		{"still limited", 429, 429, startRateLimit, startRateLimit, false, []string{"start", "start"}, startRateLimit},
		{"replacement after retry", 429, 412, startRateLimit, "failed_precondition: machine getting replaced, refusing to start", false, []string{"start", "start"}, "machine getting replaced"},
		{"creation after retry", 429, 412, startRateLimit, "failed_precondition: unable to start machine from current state: 'created'", false, []string{"start", "start"}, "unable to start"},
		{"other throttle", 429, 200, "another throttle", "", false, []string{"start"}, "another throttle"},
		{"other status", 403, 200, startRateLimit, "", false, []string{"start"}, startRateLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := time.Now()
				var calls []string
				err := runRateLimitFixture(t, t.Context(), tc.wait, "stopped", "stopped", &calls, func(attempt int) (int, string) {
					if attempt == 1 {
						return tc.first, tc.firstMessage
					}
					return tc.second, tc.secondMessage
				})
				if tc.first == 429 && tc.firstMessage == startRateLimit {
					require.Equal(t, time.Second, time.Since(before))
				}
				require.Equal(t, tc.want, calls)
				if tc.wantError == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantError)
					require.NotContains(t, err.Error(), "retrying rate-limited start")
				}
			})
		})
	}
}

func TestRateLimitedStartRechecksState(t *testing.T) {
	for _, tc := range []struct {
		initial, current string
		starts           int
		wantErr          bool
	}{
		{"suspended", "suspended", 2, false}, {"failed", "failed", 2, false}, {"archived", "archived", 2, false},
		{"stopped", "started", 1, false}, {"suspended", "stopped", 1, true},
	} {
		t.Run(tc.initial+" to "+tc.current, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls []string
				err := runRateLimitFixture(t, t.Context(), false, tc.initial, tc.current, &calls, func(attempt int) (int, string) {
					if attempt == 1 {
						return 429, startRateLimit
					}
					return 200, ""
				})
				require.Len(t, calls, tc.starts)
				if tc.wantErr {
					require.ErrorContains(t, err, "before retrying start")
				} else {
					require.NoError(t, err)
				}
			})
		})
	}
}

func TestCreatedAfterRateLimitedStart(t *testing.T) {
	const refused = "failed_precondition: unable to start machine from current state: 'created'"
	for _, tc := range []struct {
		name, id, state, version, host string
		healthVersion, wantError       string
	}{
		{"started", "test-machine", "started", "v1", "ok", "", ""},
		{"stopped", "test-machine", "stopped", "v1", "ok", "", refused},
		{"replaced", "test-machine", "started", "v2", "ok", "", refused},
		{"wrong machine", "other", "started", "v1", "ok", "", refused},
		{"cached state", "test-machine", "started", "v1", "unreachable", "", refused},
		{"healthy", "test-machine", "started", "v1", "ok", "v1", ""},
		{"replaced during checks", "test-machine", "started", "v1", "ok", "v2", "expected version v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls []string
				want := []string{"start", "start", "release", "wait", "get"}
				const snapshot = `{"id":%q,"state":%q,"version":%q,"host_status":%q,"checks":[{"name":"ready","status":%q}]}`
				after := []string{fmt.Sprintf(snapshot, tc.id, tc.state, tc.version, tc.host, "warning")}
				if tc.healthVersion != "" {
					want = append(want, "get")
					after = append(after, fmt.Sprintf(snapshot, tc.id, tc.state, tc.healthVersion, tc.host, "passing"))
				}
				err := runRateLimitFixture(t, t.Context(), tc.healthVersion != "", "created", "created", &calls, func(attempt int) (int, string) {
					if attempt == 1 {
						return 429, startRateLimit
					}
					return 412, refused
				}, after...)
				require.Equal(t, want, calls)
				if tc.wantError == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantError)
				}
			})
		})
	}
}

func TestCancelRateLimitedStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		before := time.Now()
		var calls []string
		err := runRateLimitFixture(t, ctx, false, "stopped", "stopped", &calls, func(int) (int, string) {
			time.AfterFunc(100*time.Millisecond, cancel)
			return 429, startRateLimit
		})
		require.Equal(t, 100*time.Millisecond, time.Since(before))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, []string{"start"}, calls)
	})
}

func runRateLimitFixture(t *testing.T, ctx context.Context, wait bool, initialState, currentState string, calls *[]string, start func(int) (int, string), afterWait ...string) error {
	t.Helper()
	const path = "/v1/apps/test-app/machines/test-machine"
	var waited bool
	var safetyReads int
	client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: startTransport(func(r *http.Request) (*http.Response, error) {
		status, body := 200, "{}"
		switch r.Method + " " + r.URL.Path {
		case "GET " + path:
			if waited {
				require.NotEmpty(t, afterWait)
				*calls = append(*calls, "get")
				body, afterWait = afterWait[0], afterWait[1:]
				break
			}
			state, host, version, id := initialState, "ok", "v1", "test-machine"
			if len(*calls) > 0 {
				if currentState == "rate-limited" {
					*calls = append(*calls, "get")
					status, body = 429, fmt.Sprintf(`{"error":%q}`, startRateLimit)
					break
				}
				if rest, ok := strings.CutPrefix(currentState, "rate-limited-once"); ok {
					*calls = append(*calls, "get")
					safetyReads++
					if safetyReads == 1 {
						status, body = 429, fmt.Sprintf(`{"error":%q}`, startRateLimit)
						break
					}
					state = strings.TrimPrefix(rest, ":")
					if state == "" {
						state = "stopped"
					}
					parts := strings.Split(state, ":")
					state = parts[0]
					if len(parts) > 1 {
						switch parts[1] {
						case "unreachable":
							host = "unreachable"
						case "wrong-id":
							id = "other-machine"
						case "new-version":
							version = "v2"
						case "forbidden":
							status = http.StatusForbidden
						}
					}
				} else {
					state = currentState
				}
			}
			body = fmt.Sprintf(`{"id":%q,"instance_id":"v1","version":%q,"host_status":%q,"state":%q}`, id, version, host, state)
			if status == http.StatusForbidden {
				body = `{"error":"denied"}`
			}
		case "POST " + path + "/lease", "GET " + path + "/lease":
			body = fmt.Sprintf(`{"data":{"nonce":"held","version":"v1","expires_at":%d}}`, time.Now().Add(time.Minute).Unix())
			if r.Method == "GET" && strings.Contains(currentState, ":lease-changed") {
				body = strings.Replace(body, "held", "other", 1)
			}
			if r.Method == "GET" && strings.Contains(currentState, ":lease-expired") {
				body = fmt.Sprintf(`{"data":{"nonce":"held","version":"v1","expires_at":%d}}`, time.Now().Add(-time.Second).Unix())
			}
		case "POST " + path + "/start":
			*calls = append(*calls, "start")
			var message string
			status, message = start(len(*calls))
			if status != 200 {
				body = fmt.Sprintf(`{"error":%q}`, message)
			}
		case "GET " + path + "/wait":
			*calls = append(*calls, "wait")
			if afterWait != nil {
				waited = true
				require.Equal(t, "v1", r.URL.Query().Get("version"))
				require.ElementsMatch(t, []string{"started", "stopped"}, r.URL.Query()["state"])
			} else {
				require.Equal(t, "started", r.URL.Query().Get("state"))
			}
		case "DELETE " + path + "/lease":
			if afterWait != nil {
				*calls = append(*calls, "release")
			}
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}

		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})})
	require.NoError(t, err)
	cmd := newStart()
	args := []string{"test-machine"}
	if wait {
		args = append(args, "--wait")
	}
	require.NoError(t, cmd.ParseFlags(args))
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(flag.NewContext(ctx, cmd.Flags()), ios)

	return runMachineStart(flapsutil.NewContextWithClient(appconfig.WithName(ctx, "test-app"), client))
}

func TestStartLookupRateLimit(t *testing.T) {
	const path = "/v1/apps/test-app/machines/test-machine"
	for _, tc := range []struct {
		name    string
		status  int
		message string
		want    []string
	}{
		{"recovers", 429, startRateLimit, []string{"get", "get", "lease", "start", "wait", "release"}},
		{"persistent", 429, startRateLimit, []string{"get", "get"}},
		{"cancelled", 429, startRateLimit, []string{"get"}},
		{"wrong machine", 429, startRateLimit, []string{"get", "get"}},
		{"unreachable", 429, startRateLimit, []string{"get", "get"}},
		{"permission", 403, startRateLimit, []string{"get"}},
		{"unrelated", 429, "other rate limit", []string{"get"}},
		{"batch", 429, startRateLimit, []string{"get"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				begin := time.Now()
				var calls []string
				client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: startTransport(func(r *http.Request) (*http.Response, error) {
					status, body := 200, "{}"
					switch r.Method + " " + r.URL.Path {
					case "GET " + path:
						calls = append(calls, "get")
						if len(calls) == 1 || tc.name == "persistent" {
							status, body = tc.status, fmt.Sprintf(`{"error":%q}`, tc.message)
							if tc.name == "cancelled" {
								time.AfterFunc(time.Millisecond, cancel)
							}
						} else {
							id, host := "test-machine", "ok"
							if tc.name == "wrong machine" {
								id = "other"
							}
							if tc.name == "unreachable" {
								host = "unreachable"
							}
							body = fmt.Sprintf(`{"id":%q,"version":"v1","host_status":%q,"state":"stopped"}`, id, host)
						}
					case "POST " + path + "/lease":
						calls = append(calls, "lease")
						body = `{"status":"success","data":{"nonce":"held","version":"v1"}}`
					case "POST " + path + "/start":
						calls = append(calls, "start")
						require.Equal(t, []string{"held"}, r.Header[flaps.NonceHeader])
					case "GET " + path + "/wait":
						calls = append(calls, "wait")
					case "DELETE " + path + "/lease":
						calls = append(calls, "release")
					default:
						return nil, fmt.Errorf("unexpected route %s", r.URL.Path)
					}

					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})})
				require.NoError(t, err)
				cmd := newStart()
				args := []string{"test-machine", "--wait"}
				if tc.name == "batch" {
					args = append(args, "second")
				}
				require.NoError(t, cmd.ParseFlags(args))
				ios, _, _, _ := iostreams.Test()
				ctx = iostreams.NewContext(flag.NewContext(ctx, cmd.Flags()), ios)
				err = runMachineStart(flapsutil.NewContextWithClient(appconfig.WithName(ctx, "test-app"), client))
				require.Equal(t, tc.want, calls)
				if tc.name == "recovers" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
				if len(calls) > 1 {
					require.Equal(t, 2*time.Second, time.Since(begin))
				}
				if tc.name == "cancelled" {
					require.ErrorIs(t, err, context.Canceled)
				}
			})
		})
	}
}

// Ensure a throttled safety read after a refused start is distinct from a second start refusal.
func TestStartRecheckThrottled(t *testing.T) {

	for _, tc := range []struct {
		state, step string
		calls       []string
	}{
		{"rate-limited", "read_machine", []string{"start", "get", "get"}},
		{"stopped", "retry_start", []string{"start", "start"}},
	} {
		t.Run(tc.step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
				defer provider.Shutdown(context.Background())
				ctx, span := provider.Tracer("test").Start(t.Context(), "start")
				var calls []string
				err := runRateLimitFixture(t, ctx, false, "stopped", tc.state, &calls, func(int) (int, string) { return 429, startRateLimit })
				span.End()
				require.ErrorContains(t, err, "rate limit exceeded")
				require.Equal(t, tc.calls, calls)
				var steps []string
				for _, event := range rec.Ended()[0].Events() {
					if event.Name == "machine.start.recheck" {
						require.Contains(t, event.Attributes, attribute.Bool("machine.start.failed", true))
						require.Contains(t, event.Attributes, attribute.Bool("machine.start.rate_limited", true))
						for _, a := range event.Attributes {
							if a.Key == "machine.start.step" {
								steps = append(steps, a.Value.AsString())
							}
						}
					}
				}
				require.Equal(t, []string{tc.step}, steps)
			})
		})
	}
}

// A throttled safety read must not consume the one permitted start retry:
// after one bounded re-read the usual version/state/lease checks decide.
func TestRateLimitedStartSafetyReadRecovers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		current   string
		wait      bool
		want      []string
		wantError string
	}{
		{"recovers", "rate-limited-once", false, []string{"start", "get", "get", "start"}, ""},
		{"recovers and waits", "rate-limited-once", true, []string{"start", "get", "get", "start", "wait"}, ""},
		{"already started", "rate-limited-once:started", false, []string{"start", "get", "get"}, ""},
		{"cached started state", "rate-limited-once:started:unreachable", false, []string{"start", "get", "get"}, "could not be confirmed"},
		{"wrong machine", "rate-limited-once:started:wrong-id", false, []string{"start", "get", "get"}, "could not be confirmed"},
		{"version changed", "rate-limited-once:stopped:new-version", false, []string{"start", "get", "get"}, "changed version"},
		{"lease changed", "rate-limited-once:stopped:lease-changed", false, []string{"start", "get", "get"}, "no longer holds"},
		{"lease expired", "rate-limited-once:stopped:lease-expired", false, []string{"start", "get", "get"}, "deadline exceeded"},
		{"unrelated refusal", "rate-limited-once:stopped:forbidden", false, []string{"start", "get", "get"}, "denied"},
		{"state changed", "rate-limited-once:suspended", false, []string{"start", "get", "get"}, "before retrying start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := time.Now()
				var calls []string
				err := runRateLimitFixture(t, t.Context(), tc.wait, "stopped", tc.current, &calls, func(attempt int) (int, string) {
					if attempt == 1 {
						return 429, startRateLimit
					}
					return 200, ""
				})
				// One second before the safety read, one more before its re-read.
				require.Equal(t, 2*time.Second, time.Since(before))
				require.Equal(t, tc.want, calls)
				if tc.wantError == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantError)
				}
			})
		})
	}
}

func TestCancelRateLimitedSafetyRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(1500*time.Millisecond, cancel)
		before := time.Now()
		var calls []string
		err := runRateLimitFixture(t, ctx, false, "stopped", "rate-limited-once", &calls, func(int) (int, string) {
			return 429, startRateLimit
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1500*time.Millisecond, time.Since(before))
		require.Equal(t, []string{"start", "get"}, calls)
	})
}
