package sprites

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
)

// Like fly.toml, a .sprite file that supplies a command's sprite supplies
// its organization too, ahead of FLY_ORG.
func TestSpriteFileOrgBeatsFlyOrg(t *testing.T) {
	cases := []struct {
		name string
		cmd  func() *cobra.Command
		args []string
		want string
	}{
		{"sprite from the file", newInfo, nil, "from-file"},
		{"exec takes the file's sprite", newExec, []string{"--", "ls"}, "from-file"},
		{"api with the file's sprite", newAPI, []string{"/checkpoints"}, "from-file"},
		{"file path without a sprite", newFilePush, []string{"a.txt", "/tmp/a.txt"}, "from-file"},
		{"sprite named as an argument", newInfo, []string{"other"}, "from-env"},
		{"sprite named with --sprite", newInfo, []string{"--sprite", "other"}, "from-env"},
		{"sprite named inline in a path", newFilePush, []string{"a.txt", "other:/tmp/a.txt"}, "from-env"},
		{"automation command after --", func() *cobra.Command { return newAutomationsPut("create") }, []string{"nightly", "--cron", "0 3 * * *", "--exec", "--", "make", "backup"}, "from-file"},
		{"automation with its sprite before --", func() *cobra.Command { return newAutomationsPut("create") }, []string{"other", "nightly", "--exec", "--", "make"}, "from-env"},
		{"service command after --", newServicesRegister, []string{"web", "--", "python3", "-m", "http.server"}, "from-file"},
		{"inline sprite after -- in a path", newFilePush, []string{"--", "-data.txt", "other:/tmp/"}, "from-env"},
		{"sprite named after --", newInfo, []string{"--", "other"}, "from-env"},
		{"list covers the organization", newList, nil, "from-env"},
		{"create names a new sprite", newCreate, []string{"new-sprite"}, "from-env"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, tc.cmd(), tc.args...)
			t.Setenv("FLY_ORG", "from-env")
			require.NoError(t, writeSpriteFile(e.workDir, "from-file", "dev"))

			org, err := resolveOrg(e.ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.want, org)
		})
	}
}

// A file with a sprite but no organization leaves FLY_ORG in charge.
func TestSpriteFileWithoutOrgKeepsFlyOrg(t *testing.T) {
	e := newEnv(t, newInfo())
	t.Setenv("FLY_ORG", "from-env")
	writeFile(t, e.workDir, ".sprite", `{"sprite":"dev"}`)

	org, err := resolveOrg(e.ctx)
	require.NoError(t, err)
	assert.Equal(t, "from-env", org)
}

func TestSpriteFileConflictingOrgFlagErrors(t *testing.T) {
	e := newEnv(t, newInfo(), "--org", "other")
	t.Setenv("FLY_ORG", "from-env")
	require.NoError(t, writeSpriteFile(e.workDir, "from-file", "dev"))

	// --org is explicit, so it wins the organization...
	org, err := resolveOrg(e.ctx)
	require.NoError(t, err)
	assert.Equal(t, "other", org)

	// ...and the file's sprite, in another organization, is refused.
	_, err = (&session{Org: org}).namedSprite(e.ctx, "")
	require.ErrorContains(t, err, "the .sprite file names sprite dev in organization from-file, but --org other was passed")
	assert.NotErrorIs(t, err, errNoSprite)
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "pass --sprite")

	// The same organization is no conflict.
	e = newEnv(t, newInfo(), "--org", "from-file")
	require.NoError(t, writeSpriteFile(e.workDir, "from-file", "dev"))
	name, err := (&session{Org: "from-file"}).namedSprite(e.ctx, "")
	require.NoError(t, err)
	assert.Equal(t, "dev", name)

	// A command naming its sprite never reads the file.
	e = newEnv(t, newInfo(), "--org", "other", "--sprite", "mine")
	require.NoError(t, writeSpriteFile(e.workDir, "from-file", "dev"))
	name, err = (&session{Org: "other"}).namedSprite(e.ctx, "")
	require.NoError(t, err)
	assert.Equal(t, "mine", name)
}

// api works without a sprite, so --org for another organization makes it an
// organization-level call rather than an error.
func TestSpriteFileOrgFlagAPIGoesWithoutSprite(t *testing.T) {
	e := newEnv(t, newAPI(), "--org", "other", "/v1/sprites")
	require.NoError(t, writeSpriteFile(e.workDir, "from-file", "dev"))

	_, err := (&session{Org: "other"}).namedSprite(e.ctx, "")
	require.ErrorIs(t, err, errNoSprite)
}
