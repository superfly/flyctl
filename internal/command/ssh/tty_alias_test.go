package ssh

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/cmdutil/preparers"
	"github.com/superfly/flyctl/internal/flag"
)

// --tty is fly sprites exec's name for --pty.
func TestConsoleTTYIsAnAliasForPty(t *testing.T) {
	cmd := newConsole()
	require.NoError(t, cmd.ParseFlags([]string{"--tty"}))

	ctx, err := preparers.ApplyAliases(flag.NewContext(context.Background(), cmd.Flags()))
	require.NoError(t, err)

	assert.True(t, flag.GetBool(ctx, "pty"))
}
