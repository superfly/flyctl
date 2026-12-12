//go:build unix

package projectfile

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReadProjectFileRejectsFIFO(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, unix.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	_, err := Read(root, ".", "pipe")
	require.ErrorContains(t, err, "regular file")
}
