//go:build !windows

package sprites

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A FIFO would block the read waiting for a writer, so it is skipped, both
// inside a directory and when named, as is a symlink to one.
func TestFilePushSkipsSpecialFiles(t *testing.T) {
	api := newSpritesAPI(t)
	sp := api.addSprite("dev")

	src := localTree(t, map[string]string{"real.txt": "R"})
	fifo := filepath.Join(src, "pipe")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	require.NoError(t, os.Symlink("pipe", filepath.Join(src, "pipelink")))

	e := newEnv(t, newFilePush(), "--sprite", "dev", "-r", src, "/tmp/tree")
	require.NoError(t, runFilePush(e.ctx, api.session()))

	assert.Equal(t, map[string]string{"/tmp/tree/real.txt": "R"}, remoteFiles(sp))
	assert.Equal(t,
		"Warning: skipping "+fifo+": not a regular file\n"+
			"Warning: skipping "+filepath.Join(src, "pipelink")+": symlink to a special file\n",
		e.errOut.String())

	e = newEnv(t, newFilePush(), "--sprite", "dev", fifo, filepath.Join(src, "real.txt"), "/tmp/")
	require.NoError(t, runFilePush(e.ctx, api.session()))
	assert.Equal(t, "Warning: skipping "+fifo+": not a regular file\n", e.errOut.String())
	assert.Contains(t, remoteFiles(sp), "/tmp/real.txt")
}
