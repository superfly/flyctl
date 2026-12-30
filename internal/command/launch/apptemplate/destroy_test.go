package apptemplate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func TestDestroyRecordOfMissingApp(t *testing.T) {
	ios, _, _, errOut := iostreams.Test()
	ctx := iostreams.NewContext(state.WithConfigDirectory(context.Background(), t.TempDir()), ios)
	flags := pflag.NewFlagSet("destroy", pflag.ContinueOnError)
	flags.Bool("yes", false, "")
	ctx = flagctx.NewContext(ctx, flags)

	saved := appExists
	t.Cleanup(func() { appExists = saved })
	appExists = func(context.Context, string) (bool, error) { return false, nil }

	path, err := recordPath(ctx, "example-abcd")
	require.NoError(t, err)
	data, err := json.Marshal(Record{App: "example-abcd", Org: "personal", Template: "example", Target: "machine", Created: time.Now().UTC()})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))

	require.ErrorContains(t, Destroy(ctx, "example-abcd"), "--yes flag must be specified")
	assert.FileExists(t, path)

	require.NoError(t, flags.Set("yes", "true"))
	require.NoError(t, Destroy(ctx, "example-abcd"))
	assert.Contains(t, errOut.String(), "the app example-abcd: already gone")
	assert.NoFileExists(t, path)
}
