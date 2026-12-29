package machine

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
)

func TestStartDuringExit(t *testing.T) {
	const event = "01KCN55JN7S7HJH90THW77TGT7"
	eventOf := func(kind, status string) *fly.MachineEvent {
		return &fly.MachineEvent{ID: event, Type: kind, Status: status, Source: "flyd"}
	}
	exit := eventOf("exit", "stopped")
	crash := eventOf("crash", "stopped")
	build := eventOf("update", "stopped")
	meta := &fly.MachineEvent{ID: "01KCN55JN7S7HJH90THW77TGT8", Type: "metadata_update", Status: "stopped"}
	for _, tc := range []struct {
		name, state, nonce string
		events             []*fly.MachineEvent
		want               string
		status             int
	}{
		{"before exit", "started", "held", []*fly.MachineEvent{eventOf("start", "started")}, event, 503},
		{"after exit", "stopped", "held", []*fly.MachineEvent{exit}, event, 502},
		{"after crash", "stopped", "held", []*fly.MachineEvent{crash}, event, 412},
		{"metadata after exit", "stopped", "held", []*fly.MachineEvent{meta, exit}, meta.ID, 412},
		{"stopped build", "stopped", "held", []*fly.MachineEvent{build}, "", 412},
		{"metadata after build", "stopped", "held", []*fly.MachineEvent{meta, build, exit}, "", 412},
		{"metadata alone", "stopped", "held", []*fly.MachineEvent{meta}, "", 412},
		{"redirect", "stopped", "held", []*fly.MachineEvent{exit}, event, 307},
		{"active refusal", "stopped", "held", []*fly.MachineEvent{exit}, event, 412},
		{"other source", "stopped", "held", []*fly.MachineEvent{{ID: event, Type: "exit", Status: "stopped", Source: "user"}}, "", 412},
		{"no lease", "stopped", "", []*fly.MachineEvent{exit}, "", 412},
		{"other state", "suspended", "held", []*fly.MachineEvent{eventOf("suspension", "suspended")}, "", 412},
		{"before a replacement", "starting", "held", []*fly.MachineEvent{eventOf("start", "starting")}, "", 503},
		{"missing events", "stopped", "held", nil, "", 503},
		{"redirect without event", "starting", "held", nil, "", 307},
		{"mismatched state", "started", "held", []*fly.MachineEvent{exit}, "", 412},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := config.NewContext(t.Context(), &config.Config{})
				var starts []string
				client, err := flapsutil.NewClientWithOptions(ctx, flaps.NewClientOpts{Transport: startTransport(func(r *http.Request) (*http.Response, error) {
					require.Equal(t, "POST /v1/apps/test-app/machines/test-machine/start", r.Method+" "+r.URL.Path)
					require.Equal(t, tc.nonce, strings.Join(r.Header[flaps.NonceHeader], ","))
					starts = append(starts, r.Header.Get("Fly-Machine-Start-From-Event"))
					header := make(http.Header)
					if tc.status == 307 {
						header.Set("Location", r.URL.Path)
					}

					return &http.Response{StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader(`{"error":"failed_precondition: machine still active, refusing to start"}`)), Request: r}, nil
				})})
				require.NoError(t, err)
				m := &fly.Machine{ID: "test-machine", Version: "v1", State: tc.state, HostStatus: fly.HostStatusOk, LeaseNonce: tc.nonce, Events: tc.events}
				err = startSelected(flapsutil.NewContextWithClient(ctx, client), "test-app", m, false)
				require.Error(t, err)
				if tc.status == 307 {
					require.ErrorContains(t, err, "refusing to redirect")
				}
				require.Equal(t, []string{tc.want}, starts)
			})
		})
	}
}
