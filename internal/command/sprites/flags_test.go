package sprites

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/cmdutil/preparers"
	"github.com/superfly/flyctl/internal/flag"
)

// These cover the spellings sprites shares with the rest of flyctl, so the
// flags people use on fly machine and fly ssh work here too.

func TestExecEnvShorthand(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("dev")

	e := newEnv(t, newExec(), "--sprite", "dev", "-e", "A=1", "-e", "B=2", "--no-stdin", "--", "env")
	require.NoError(t, runExec(e.ctx, api.session()))

	assert.Equal(t, []string{"A=1", "B=2"}, api.lastExecQuery()["env"])
}

// --pty is fly ssh console's name for --tty. It is an alias, which flyctl
// resolves before a command runs.
func TestExecPtyIsAnAliasForTTY(t *testing.T) {
	e := newEnv(t, newExec(), "--sprite", "dev", "--pty", "top")
	ctx, err := preparers.ApplyAliases(e.ctx)
	require.NoError(t, err)

	assert.True(t, flag.GetBool(ctx, "tty"))
}

func TestDestroyForceIsHidden(t *testing.T) {
	f := newDestroy().Flags().Lookup("force")
	require.NotNil(t, f, "--force must keep working for scripts written for the sprite CLI")
	assert.True(t, f.Hidden)
}

func TestListQuietInTerminal(t *testing.T) {
	api := newSpritesAPI(t)
	api.addSprite("alpha")
	api.addSprite("beta")

	e := newEnv(t, newList(), "-q")
	e.ios.SetStdoutTTY(true)
	require.NoError(t, runList(e.ctx, api.session()))

	assert.Equal(t, "alpha\nbeta\n", e.out.String())
}

func TestListQuietWithWatch(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newList(), "--quiet", "--watch")
	assert.EqualError(t, runList(e.ctx, api.session()), "--quiet cannot be combined with --watch")
}

func TestListQuietWithJSON(t *testing.T) {
	api := newSpritesAPI(t)

	e := newEnv(t, newList(), "-q", "--json")
	assert.EqualError(t, runList(e.ctx, api.session()), "--quiet cannot be combined with --json")
}
