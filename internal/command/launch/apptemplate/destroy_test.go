package apptemplate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func TestDestroyRecordOfMissingApp(t *testing.T) {
	ios, _, _, errOut := iostreams.Test()
	ctx := iostreams.NewContext(state.WithConfigDirectory(context.Background(), t.TempDir()), ios)

	saved := appExists
	t.Cleanup(func() { appExists = saved })
	appExists = func(context.Context, string) (bool, error) { return false, nil }

	path, err := recordPath(ctx, "homarr-test-wzkx")
	require.NoError(t, err)
	data, err := json.Marshal(Record{App: "homarr-test-wzkx", Org: "personal", Template: "homarr", Target: "machine", Created: time.Now().UTC()})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, data, 0o600))

	require.NoError(t, Destroy(ctx, "homarr-test-wzkx"))
	assert.Contains(t, errOut.String(), "the app homarr-test-wzkx: already gone")
	assert.NoFileExists(t, path)
}
