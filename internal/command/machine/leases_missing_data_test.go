package machine

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

// FindLease can return a lease with no data. leases view and leases clear
// used to panic on lease.Data; they now treat it as no lease.
func TestLeaseCommandsSkipLeasesWithoutData(t *testing.T) {
	leases := map[string]*fly.MachineLease{
		"empty":   {Status: "success"},
		"nonce":   {Status: "success", Data: &fly.MachineLeaseData{}},
		"missing": nil,
		"held":    {Status: "success", Data: &fly.MachineLeaseData{Nonce: "n-held", Owner: "me@example.com"}},
	}
	var released []string
	client := &mock.FlapsClient{
		GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
			return &fly.Machine{ID: id, State: "started"}, nil
		},
		FindLeaseFunc: func(_ context.Context, _, id string) (*fly.MachineLease, error) {
			return leases[id], nil
		},
		ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
			released = append(released, id+"="+nonce)

			return nil
		},
	}
	run := func(t *testing.T, cmdFn func(context.Context) error, flags *pflag.FlagSet) string {
		t.Helper()
		ios, _, out, _ := iostreams.Test()
		ctx := iostreams.NewContext(flag.NewContext(t.Context(), flags), ios)
		ctx = config.NewContext(ctx, &config.Config{})
		ctx = appconfig.WithName(ctx, "app")
		ctx = flapsutil.NewContextWithClient(ctx, client)
		require.NoError(t, cmdFn(ctx))

		return out.String()
	}

	t.Run("view", func(t *testing.T) {
		cmd := newLeaseView()
		require.NoError(t, cmd.ParseFlags([]string{"empty", "missing", "held"}))
		out := run(t, runLeaseView, cmd.Flags())
		assert.Contains(t, out, "n-held")
		assert.NotContains(t, out, "empty")

		cmd = newLeaseView()
		require.NoError(t, cmd.ParseFlags([]string{"empty"}))
		assert.Equal(t, "No leases found\n", run(t, runLeaseView, cmd.Flags()))
	})

	t.Run("clear", func(t *testing.T) {
		released = nil
		cmd := newLeaseClear()
		require.NoError(t, cmd.ParseFlags([]string{"empty", "nonce", "missing", "held"}))
		out := run(t, runLeaseClear, cmd.Flags())
		assert.Equal(t, []string{"held=n-held"}, released)
		assert.Contains(t, out, "clearing lease for machine held")
		assert.NotContains(t, out, "clearing lease for machine empty")
	})
}
