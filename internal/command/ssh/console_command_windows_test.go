package ssh

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	client "github.com/superfly/flyctl/ssh"
)

func TestCommandWithMissingWindowsStdin(t *testing.T) {
	conn := remoteTestClient(t, sendExitStatus(0))
	saved := os.Stdin
	os.Stdin = nil // os.File.Fd returns InvalidHandle for a missing file.
	defer func() { os.Stdin = saved }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, Console(ctx, &client.Client{Client: conn}, "true", false, SessionTarget{}))
}
