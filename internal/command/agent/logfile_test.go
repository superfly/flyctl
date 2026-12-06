package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRotatingLogWriterCapsSizeAndKeepsOneGeneration(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "flyctl-agent-123.log")

	const capBytes = 1024
	w, err := openRotatingLogWriter(logPath, capBytes)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	line := bytes.Repeat([]byte("a"), 300)
	for range 12 {
		n, writeErr := w.Write(line)
		require.NoError(t, writeErr)
		require.Equal(t, len(line), n)
	}
	require.NoError(t, w.Close())

	activeInfo, err := os.Stat(logPath)
	require.NoError(t, err)
	require.LessOrEqual(t, activeInfo.Size(), int64(capBytes))

	prevPath := filepath.Join(dir, "flyctl-agent-123.1.log")
	prevInfo, err := os.Stat(prevPath)
	require.NoError(t, err)
	require.LessOrEqual(t, prevInfo.Size(), int64(capBytes))
	require.Greater(t, prevInfo.Size(), int64(0))

	entries, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestRotatingLogWriterCountsExistingBytesBeforeAppending(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "existing.log")
	require.NoError(t, os.WriteFile(logPath, bytes.Repeat([]byte("x"), 900), 0o600))

	w, err := openRotatingLogWriter(logPath, 1000)
	require.NoError(t, err)

	_, err = w.Write(bytes.Repeat([]byte("y"), 250))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	activeData, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("y"), 250), activeData)

	prevData, err := os.ReadFile(filepath.Join(dir, "existing.1.log"))
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("x"), 900), prevData)
}

func TestRotatingLogWriterReplacesUnlinkedLogDirectoryAndFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-logs")
	logPath := filepath.Join(dir, "unlinked.log")

	w, err := openRotatingLogWriter(logPath, 512)
	require.NoError(t, err)

	_, err = w.Write(bytes.Repeat([]byte("1"), 400))
	require.NoError(t, err)

	// Simulate user running `rm -rf ~/.fly/agent-logs` while the daemon is still alive.
	require.NoError(t, os.RemoveAll(dir))

	_, err = w.Write(bytes.Repeat([]byte("2"), 300))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	recreated, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("2"), 300), recreated)
}
