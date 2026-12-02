package machine

import (
	"context"
	"errors"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/mock"
	"testing"
	"time"
)

func TestHealthCancelDuringSuccessfulGetProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &mock.FlapsClient{GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
		cancel()
		return &fly.Machine{}, nil
	}}
	lm := newTestLeasableMachine(client, &fly.Machine{ID: "m1", Config: &fly.MachineConfig{Checks: map[string]fly.MachineCheck{"alive": {}}}})
	if err := lm.WaitForHealthchecksToPass(ctx, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled with zero reported checks: got %v", err)
	}
}
