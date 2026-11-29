package ssh

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSFTPGetRequiresRemotePath(t *testing.T) {
	cmd := newGet()
	require.Error(t, cmd.Args(cmd, nil))
	require.NoError(t, cmd.Args(cmd, []string{"/etc/hosts"}))
	require.NoError(t, cmd.Args(cmd, []string{"/etc/hosts", "hosts"}))
}
