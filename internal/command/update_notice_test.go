package command

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/cache"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/update"
	"github.com/superfly/flyctl/iostreams"
)

func TestUpdateNoticeWithAutoUpdateOff(t *testing.T) {
	t.Setenv("FLY_UPDATE_CHECK", "1")

	root := &cobra.Command{Use: "fly"}
	status := &cobra.Command{Use: "status"}
	root.AddCommand(status)

	c := cache.New()
	c.SetLatestRelease(c.Channel(), &update.Release{Version: "2099.1.1"})

	ios, _, _, errOut := iostreams.Test()
	ctx := logger.NewContext(t.Context(), logger.New(io.Discard, logger.Info, false))
	ctx = iostreams.NewContext(ctx, ios)
	ctx = NewContext(ctx, status)
	ctx = cache.NewContext(ctx, c)
	ctx = config.NewContext(ctx, &config.Config{AutoUpdate: false})

	_, err := promptAndAutoUpdate(ctx)
	require.NoError(t, err)
	require.Contains(t, errOut.String(), "Update available")
	require.Contains(t, errOut.String(), "2099.1.1")
}
