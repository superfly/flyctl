package launch

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag/flagctx"
)

func TestTemplateFlagsNeedATemplate(t *testing.T) {
	for args, want := range map[string]string{
		"--input A=1":     "--input needs --template",
		"--target sprite": "--target needs --template",
		"--template=":     "--template needs a template's ID or a folder",
	} {
		cmd := New()
		require.NoError(t, cmd.ParseFlags(strings.Fields(args)))
		ctx := flagctx.NewContext(context.Background(), cmd.Flags())
		assert.EqualError(t, run(ctx), want, args)
	}
}
