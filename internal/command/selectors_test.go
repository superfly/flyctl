package command

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/cmdutil/preparers"
	"github.com/superfly/flyctl/internal/flag"
)

// Ensure selector flags trim individual values, including entries passed through a list alias.
func TestNormalizeSelectorFlags(t *testing.T) {
	cmd := &cobra.Command{}
	flag.Add(cmd, flag.Org(), flag.Region(), flag.MPGCluster(),
		flag.String{Name: "primary-region"},
		flag.String{Name: "machine"},
		flag.StringSlice{Name: "regions", Aliases: []string{"only-regions"}},
		flag.StringSlice{Name: "only-machines"},
	)
	require.NoError(t, cmd.ParseFlags([]string{
		"--org", " acme\r", "--region", "iad, ord\r", "--primary-region", " sea ",
		"--machine", " machine-1 ", "--cluster", " cluster-1\r",
		"--only-regions", " sea, lax ", "--only-machines", " machine-1, machine-2\r",
	}))

	ctx := flag.NewContext(t.Context(), cmd.Flags())
	_, err := preparers.ApplyAliases(ctx)
	require.NoError(t, err)
	_, err = normalizeSelectorFlags(ctx)
	require.NoError(t, err)
	require.Equal(t, "acme", flag.GetOrg(ctx))
	require.Equal(t, "iad,ord", flag.GetRegion(ctx))
	require.Equal(t, "sea", flag.GetString(ctx, "primary-region"))
	require.Equal(t, "machine-1", flag.GetString(ctx, "machine"))
	require.Equal(t, "cluster-1", flag.GetMPGClusterID(ctx))
	require.Equal(t, []string{"sea", "lax"}, flag.GetStringSlice(ctx, "regions"))
	require.Equal(t, []string{"machine-1", "machine-2"}, flag.GetStringSlice(ctx, "only-machines"))

	require.NoError(t, cmd.Flags().Set("region", "iad, \t"))
	_, err = normalizeSelectorFlags(ctx)
	require.ErrorContains(t, err, "region code cannot be empty")
}
