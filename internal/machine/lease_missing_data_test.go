package machine

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

// A lease response without data used to panic on lease.Data.Nonce. Inside
// AcquireLeases that panic happened in a pool goroutine and crashed the
// whole command.
func TestAcquireLeasesRejectsLeaseWithoutData(t *testing.T) {
	for name, lease := range map[string]*fly.MachineLease{
		"nil response": nil,
		"no data":      {Status: "failure", Code: "held", Message: "held by someone else"},
		"no nonce":     {Status: "success", Data: &fly.MachineLeaseData{}},
	} {
		t.Run(name, func(t *testing.T) {
			var released []string
			client := &mock.FlapsClient{
				AcquireLeaseFunc: func(_ context.Context, _, id string, _ *int) (*fly.MachineLease, error) {
					if id == "bad" {
						return lease, nil
					}

					return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: "nonce-" + id}}, nil
				},
				ReleaseLeaseFunc: func(_ context.Context, _, id, nonce string) error {
					assert.Equal(t, "nonce-"+id, nonce)
					released = append(released, id)

					return nil
				},
			}
			ios, _, _, _ := iostreams.Test()
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), client)

			_, release, err := AcquireLeases(ctx, "app", []*fly.Machine{{ID: "bad", HostStatus: fly.HostStatusOk}})
			require.ErrorContains(t, err, "failed to obtain lease on machine bad")
			release()
			assert.Empty(t, released)

			m, _, err := AcquireLease(ctx, "app", &fly.Machine{ID: "bad"})
			require.Error(t, err)
			assert.Nil(t, m)
			if lease != nil && lease.Message != "" {
				assert.ErrorContains(t, err, "(status failure, code held): held by someone else")
			}
		})
	}
}
