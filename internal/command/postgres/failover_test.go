package postgres

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestStartFlexMachineRetriesIncompleteStopCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starts := 0
		client := &mock.FlapsClient{
			StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
				starts++
				if starts == 1 {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: 412,
						OriginalError:      errors.New("machine still active, refusing to start"),
					}
				}

				return &fly.MachineStartResponse{}, nil
			},
			WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
			GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
				return &fly.Machine{Version: "v1", State: "stopped"}, nil
			},
		}
		ctx := flapsutil.NewContextWithClient(t.Context(), client)

		err := startFlexMachine(ctx, "pg-app", &fly.Machine{ID: "machine", Version: "v1", LeaseNonce: "lease"})
		require.NoError(t, err)
		assert.Equal(t, 2, starts)
	})
}

func TestStartFlexMachineAcceptsConcurrentStart(t *testing.T) {
	client := &mock.FlapsClient{
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			return nil, &flaps.FlapsError{
				ResponseStatusCode: 412,
				OriginalError:      errors.New("machine still active, refusing to start"),
			}
		},
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return &fly.Machine{Version: "v1", State: "started"}, nil
		},
	}
	ctx := flapsutil.NewContextWithClient(t.Context(), client)

	err := startFlexMachine(ctx, "pg-app", &fly.Machine{ID: "machine", Version: "v1", LeaseNonce: "lease"})
	require.NoError(t, err)
}

func TestStartFlexMachineWaitRejectsReplacement(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/v1/apps/pg-app/machines/machine/start":
					w.WriteHeader(status)
					if status == http.StatusConflict {
						_, _ = io.WriteString(w, `{"error":"aborted: machine still attempting to start"}`)
					} else {
						_, _ = io.WriteString(w, "{}")
					}
				case "/v1/apps/pg-app/machines/machine/wait":
					assert.Equal(t, []string{"started"}, r.URL.Query()["state"])
					if r.URL.Query().Get("version") == "v1" {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `{"error":"original version gone"}`)

						return
					}
					_, _ = io.WriteString(w, "{}")
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("FLY_FLAPS_BASE_URL", server.URL)
			client, err := flaps.NewWithOptions(t.Context(), flaps.NewClientOpts{})
			require.NoError(t, err)
			ctx := flapsutil.NewContextWithClient(t.Context(), client)
			err = startFlexMachine(ctx, "pg-app", &fly.Machine{ID: "machine", Version: "v1", LeaseNonce: "lease"})
			require.ErrorContains(t, err, "original version gone")
			require.Equal(t, []string{"POST /v1/apps/pg-app/machines/machine/start", "GET /v1/apps/pg-app/machines/machine/wait"}, requests)
		})
	}
}

func TestStartFlexMachineDoesNotRetryUnrelatedErrors(t *testing.T) {
	starts := 0
	wantErr := &flaps.FlapsError{ResponseStatusCode: 412, OriginalError: errors.New("machine is being replaced")}
	client := &mock.FlapsClient{
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			starts++
			return nil, wantErr
		},
	}
	ctx := flapsutil.NewContextWithClient(t.Context(), client)

	err := startFlexMachine(ctx, "pg-app", &fly.Machine{ID: "machine", Version: "v1", LeaseNonce: "lease"})
	assert.ErrorIs(t, err, wantErr)
	assert.Equal(t, 1, starts)
}

func TestHandleFlexFailoverFailureLeavesStartedLeaderAlone(t *testing.T) {
	leader := &fly.Machine{
		ID: "leader", Version: "v1",
		State:  "started",
		Checks: []*fly.MachineCheckStatus{{Name: "role", Status: fly.Passing, Output: "primary"}},
	}
	client := &mock.FlapsClient{
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return leader, nil
		},
		FindLeaseFunc: func(context.Context, string, string) (*fly.MachineLease, error) {
			t.Fatal("must not release or reacquire a lease for an already-started leader")
			return nil, nil
		},
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			t.Fatal("must not start an already-started leader")
			return nil, nil
		},
	}
	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = flapsutil.NewContextWithClient(ctx, client)

	err := handleFlexFailoverFail(ctx, &flaps.App{Name: "pg-app"}, []*fly.Machine{leader})
	require.NoError(t, err)
}

func TestHandleFlexFailoverFailurePreservesReplacementLease(t *testing.T) {
	leader := &fly.Machine{
		ID: "leader", Version: "v1", LeaseNonce: "original",
		Checks: []*fly.MachineCheckStatus{{Name: "role", Status: fly.Passing, Output: "primary"}},
	}
	currentNonce := "replacement"
	leaseConflict := &flaps.FlapsError{ResponseStatusCode: 409, OriginalError: errors.New("lease mismatch")}
	client := &mock.FlapsClient{
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return &fly.Machine{ID: leader.ID, Version: leader.Version, State: "stopped"}, nil
		},
		FindLeaseFunc: func(context.Context, string, string) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: currentNonce}}, nil
		},
		ReleaseLeaseFunc: func(_ context.Context, _, _, nonce string) error {
			if nonce != currentNonce {
				return leaseConflict
			}
			currentNonce = ""

			return nil
		},
		StartFunc: func(_ context.Context, _, _, nonce string) (*fly.MachineStartResponse, error) {
			assert.Equal(t, "original", nonce)
			if nonce != currentNonce {
				return nil, leaseConflict
			}

			return &fly.MachineStartResponse{}, nil
		},
	}
	io, _, _, _ := iostreams.Test()
	ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), io), client)

	err := handleFlexFailoverFail(ctx, &flaps.App{Name: "pg-app"}, []*fly.Machine{leader})
	assert.ErrorIs(t, err, leaseConflict)
	assert.Equal(t, "replacement", currentNonce)
}

func TestFlexFailoverRejectsReplacementVersion(t *testing.T) {
	for _, state := range []string{"started", "stopped"} {
		for _, path := range []string{"start", "recovery"} {
			t.Run(path+"/"+state, func(t *testing.T) {
				leader := &fly.Machine{ID: "leader", Version: "v1", LeaseNonce: "lease",
					Checks: []*fly.MachineCheckStatus{{Name: "role", Status: fly.Passing, Output: "primary"}}}
				starts := 0
				client := &mock.FlapsClient{
					StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
						starts++
						require.Equal(t, 1, starts)

						return nil, &flaps.FlapsError{ResponseStatusCode: 412, OriginalError: errors.New("machine still stopping, refusing to start")}
					},
					GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
						return &fly.Machine{ID: leader.ID, Version: "v2", State: state}, nil
					},
				}
				ios, _, _, _ := iostreams.Test()
				ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), client)
				var err error
				if path == "recovery" {
					err = handleFlexFailoverFail(ctx, &flaps.App{Name: "pg-app"}, []*fly.Machine{leader})
					require.Zero(t, starts)
				} else {
					err = startFlexMachine(ctx, "pg-app", leader)
					require.Equal(t, 1, starts)
				}
				require.ErrorContains(t, err, `expected version "v1", observed "v2"`)
			})
		}
	}
}
