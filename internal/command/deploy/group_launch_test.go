package deploy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/iostreams"
)

func TestGroupLaunchOutcome(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	for _, tc := range []string{
		"delayed", "lost", "fast", "absent", "duplicate", "other attempt", "changed version",
		"wrong release", "failed", "clone", "unreachable", "cancel", "rejected", "unavailable",
		"legacy list", "legacy get", "legacy changed", "conflicting version", "missing version",
		"transient list", "transient get", "changed after retry", "read timeout", "forbidden list", "forbidden get",
	} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ios, _, _, _ := iostreams.Test()
				ctx, cancel := context.WithCancel(iostreams.NewContext(t.Context(), ios))
				defer cancel()
				var m fly.Machine
				posts, lists, gets := 0, 0, 0
				client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: updateOutcomeRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					reply := func(v any) (*http.Response, error) {
						b, err := json.Marshal(v)
						return machineResponse(req, string(b)), err
					}
					fail := func(status int) (*http.Response, error) {
						body := `{"error":"request failed"}`
						if status == http.StatusForbidden {
							body = `{"error":"denied: unexpected EOF"}`
						}
						resp := machineResponse(req, body)
						resp.StatusCode = status

						return resp, nil
					}
					switch {
					case req.Method == "POST":
						posts++
						var input fly.LaunchMachineInput
						require.NoError(t, json.NewDecoder(req.Body).Decode(&input))
						require.NotEmpty(t, input.Name)
						m = fly.Machine{ID: "m", Name: input.Name, Version: "v", InstanceID: "v", State: "started", HostStatus: fly.HostStatusOk, Config: input.Config}
						if tc == "fast" {
							return reply(m)
						}
						if tc == "lost" {
							return nil, io.ErrUnexpectedEOF
						}
						if tc == "rejected" {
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
						case tc == "forbidden list":
							return fail(403)
						case tc == "legacy list" || tc == "legacy changed":
							legacy := m
							legacy.Version = ""
							return reply([]fly.Machine{legacy})
						case tc == "missing version":
							m.Version, m.InstanceID = "", ""
						case tc == "cancel":
							cancel()
							return reply([]fly.Machine{})
						case tc == "absent" || tc == "unavailable" || tc == "delayed" && lists == 1:
							return reply([]fly.Machine{})
						case tc == "duplicate":
							return reply([]fly.Machine{m, m})
						case tc == "clone":
							m.Name = "cloned-machine"
						case tc == "other attempt":
							m.Config.Metadata[deployUpdateIDMetadataKey] = "other"
						case tc == "failed":
							m.State = "failed"
						case tc == "delayed" && lists == 2, tc == "transient list" && lists == 1:
							pending := m
							pending.State = "created"
							return reply([]fly.Machine{pending})
						}

						return reply([]fly.Machine{m})
					case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/machines/m"):
						gets++
						switch tc {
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
						case "unreachable":
							m.HostStatus = fly.HostStatusUnknown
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
				start := time.Now()
				err = md.deployCreateMachinesForGroups(ctx, ProcessGroupsDiff{groupsNeedingMachines: map[string]bool{"app": true}})
				require.Equal(t, 1, posts)
				require.LessOrEqual(t, time.Since(start), md.waitTimeout)
				switch tc {
				case "fast":
					require.NoError(t, err)
					require.Zero(t, lists)
				case "delayed", "lost", "legacy list", "legacy get", "transient list":
					require.NoError(t, err)
					require.Equal(t, 1, gets)
					if tc == "delayed" || tc == "transient list" {
						require.GreaterOrEqual(t, lists, 3)
					}
				case "transient get":
					require.NoError(t, err)
					require.Equal(t, 2, gets)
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
				case "forbidden list", "forbidden get":
					require.Error(t, err)
					require.Equal(t, 1, lists)
					require.Zero(t, time.Since(start))
				case "cancel":
					require.ErrorIs(t, err, context.Canceled)
					require.Equal(t, 1, lists)
				case "rejected":
					require.Error(t, err)
					require.Zero(t, lists)
				default:
					require.Error(t, err)
					if tc == "absent" {
						require.Greater(t, lists, 1)
					}
				}
			})
		})
	}
}
