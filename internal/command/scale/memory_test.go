package scale

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag"
)

func TestRunScaleMemoryRejectsNonPositiveSize(t *testing.T) {
	for _, size := range []string{"0", "-512"} {
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		require.NoError(t, fs.Parse([]string{"--", size}))

		err := runScaleMemory(flag.NewContext(context.Background(), fs))
		assert.ErrorContains(t, err, "memory must be greater than zero", "for %s", size)
	}
}
