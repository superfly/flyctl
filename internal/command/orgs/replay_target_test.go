package orgs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

// Without --org, the first source slug used to become the target as well.
func TestReplaySourcesNeedOrgWithSlugs(t *testing.T) {
	t.Setenv("FLY_ORG", "")

	for name, cmd := range map[string]func() error{
		"add": func() error {
			c := newReplaySourcesAdd()
			require.NoError(t, c.ParseFlags([]string{"other-org"}))
			ios, _, _, _ := iostreams.Test()
			return runReplaySourcesAdd(iostreams.NewContext(flag.NewContext(t.Context(), c.Flags()), ios))
		},
		"remove": func() error {
			c := newReplaySourcesRemove()
			require.NoError(t, c.ParseFlags([]string{"other-org"}))
			ios, _, _, _ := iostreams.Test()
			return runReplaySourcesRemove(iostreams.NewContext(flag.NewContext(t.Context(), c.Flags()), ios))
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, cmd(), "pass the organization to change with --org")
		})
	}
}
