package apps

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func TestDestroyTemplateAppTakesTheAppNames(t *testing.T) {
	for args, want := range map[string]string{
		"--template-app":                  "no app names provided",
		"example-abcd --template-app":     "no template launch of example-abcd on this computer",
		"--template-app example-abcd x-y": "no template launch of example-abcd on this computer",
	} {
		cmd := newDestroy()
		require.NoError(t, cmd.ParseFlags(strings.Fields(args)))
		ios, _, _, _ := iostreams.Test()
		ctx := iostreams.NewContext(state.WithConfigDirectory(flag.NewContext(t.Context(), cmd.Flags()), t.TempDir()), ios)
		assert.ErrorContains(t, runDestroy(ctx), want, args)
	}
}
