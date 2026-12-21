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
	for _, tc := range []string{"delayed", "lost", "fast", "absent", "duplicate", "other attempt", "changed version", "wrong release", "failed", "clone", "unreachable", "cancel", "rejected", "unavailable"} {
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
						resp := machineResponse(req, `{"error":"create failed"}`)
						resp.StatusCode = 408
						if tc == "rejected" {
							resp.StatusCode = 422
						}
						if tc == "unavailable" {
							resp.StatusCode = 503
						}

						return resp, nil
					case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/machines"):
						lists++
						tag := m.Config.Metadata[deployUpdateIDMetadataKey]
						require.NotEmpty(t, tag)
						require.Equal(t, tag, req.URL.Query().Get("metadata."+deployUpdateIDMetadataKey))
						if tc == "cancel" {
							cancel()
						}
						if tc == "absent" || tc == "cancel" || tc == "unavailable" || tc == "delayed" && lists == 1 {
							return reply([]fly.Machine{})
						}
						if tc == "duplicate" {
							return reply([]fly.Machine{m, m})
						}
						if tc == "clone" {
							m.Name = "cloned-machine"
						}
						if tc == "other attempt" {
							m.Config.Metadata[deployUpdateIDMetadataKey] = "other"
						}
						if tc == "failed" {
							m.State = "failed"
						}
						if tc == "delayed" && lists == 2 {
							pending := m
							pending.State = "created"
							return reply([]fly.Machine{pending})
						}

						return reply([]fly.Machine{m})
					case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/machines/m"):
						gets++
						if tc == "changed version" {
							m.Version = "other"
							m.InstanceID = "other"
						}
						if tc == "wrong release" {
							m.Config.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId] = "other"
						}
						if tc == "unreachable" {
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
				case "delayed", "lost":
					require.NoError(t, err)
					require.Equal(t, 1, gets)
					if tc == "delayed" {
						require.GreaterOrEqual(t, lists, 3)
					}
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
