package image

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestShowMachineImageNoMachinesJSON(t *testing.T) {
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	require.NoError(t, fs.Parse(nil))

	io, _, out, _ := iostreams.Test()
	ctx := flag.NewContext(t.Context(), fs)
	ctx = iostreams.NewContext(ctx, io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return nil, nil
		},
	})

	require.NoError(t, showMachineImage(ctx, &flaps.App{Name: "test-app"}))
	require.Equal(t, "[]", strings.TrimSpace(out.String()))
}
