package redis

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/terminal"
)

func TestProxyPasswordGoesToOutputNotLog(t *testing.T) {
	const password = "s3cret-redis-password"

	logFile := filepath.Join(t.TempDir(), "flyctl.log")
	f, err := os.Create(logFile)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })

	orig := terminal.DefaultLogger
	t.Cleanup(func() { terminal.DefaultLogger = orig })
	terminal.DefaultLogger = logger.New(f, logger.Debug, false)

	var out bytes.Buffer
	printProxyInfo(&out, "16379", password)

	require.Contains(t, out.String(), password)
	require.Contains(t, out.String(), "16379")

	logged, err := os.ReadFile(logFile)
	require.NoError(t, err)
	require.NotContains(t, string(logged), password)
}
