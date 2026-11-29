package secrets

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

// Standard input can only be read once, so a second NAME=- used to get "".
func TestSetRejectsSeveralStdinValues(t *testing.T) {
	cmd := newSet()
	require.NoError(t, cmd.ParseFlags([]string{"B=-", "A=-", "C=x"}))
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
	ctx = appconfig.WithName(ctx, "app")
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) { return &flaps.App{Name: name}, nil },
	})

	require.EqualError(t, runSet(ctx), "only one secret can read its value from standard input, but A, B all use -")
}
