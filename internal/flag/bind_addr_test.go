package flag

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flag/flagnames"
)

func TestCheckBindAddr(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "default", args: nil},
		{name: "every interface", args: []string{"--bind-addr", "0.0.0.0"}},
		{name: "explicitly empty", args: []string{"--bind-addr", ""}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fs := pflag.NewFlagSet("proxy", pflag.ContinueOnError)
			fs.String(flagnames.BindAddr, "127.0.0.1", "")
			require.NoError(t, fs.Parse(tt.args))
			ctx := flagctx.NewContext(context.Background(), fs)

			err := CheckBindAddr(ctx)
			if tt.wantErr {
				require.ErrorContains(t, err, "0.0.0.0")
			} else {
				require.NoError(t, err)
			}
		})
	}

	// A command without the flag, such as fly mpg connect, passes.
	ctx := flagctx.NewContext(context.Background(), pflag.NewFlagSet("connect", pflag.ContinueOnError))
	require.NoError(t, CheckBindAddr(ctx))
}
