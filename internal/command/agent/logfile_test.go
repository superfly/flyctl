package agent

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/flyctl"
)

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)

	return string(b)
}

func TestRotatingLogWriterCapsSizeAndKeepsOneGeneration(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "flyctl-agent-123.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))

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

	prevPath := filepath.Join(dir, "flyctl-agent-123.1.log")
	require.Len(t, readLog(t, logPath), 900)
	require.Len(t, readLog(t, prevPath), 900)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestRotatingLogWriterCountsExistingBytesBeforeAppending(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing.log")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	w, err := openRotatingLogWriter(path, 8)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	_, err = w.Write([]byte("two\n"))
	require.NoError(t, err)
	require.Equal(t, "one\ntwo\n", readLog(t, path))
	_, err = w.Write([]byte("three\n"))
	require.NoError(t, err)
	require.Equal(t, "three\n", readLog(t, path))
	require.Equal(t, "one\ntwo\n", readLog(t, filepath.Join(dir, "existing.1.log")))
}

func TestRotatingLogWriterReplacesUnlinkedLogDirectoryAndFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not allow deleting the open log")
	}
	dir := filepath.Join(t.TempDir(), "agent-logs")
	logPath := filepath.Join(dir, "unlinked.log")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	w, err := openRotatingLogWriter(logPath, 512)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	_, err = w.Write(bytes.Repeat([]byte("1"), 400))
	require.NoError(t, err)

	// Reopen on the very next write, even before hitting the limit.
	require.NoError(t, os.Remove(logPath))
	require.NoError(t, os.Remove(dir))
	_, err = w.Write([]byte("new\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	require.Equal(t, "new\n", readLog(t, logPath))
	info, err := os.Stat(logPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestAgentLogOnlyRotatesManagedFiles(t *testing.T) {
	config := t.TempDir()
	t.Setenv("FLY_CONFIG_DIR", config)
	flyctl.InitConfig()
	for _, dir := range []string{"agent-logs", "custom"} {
		t.Run(dir, func(t *testing.T) {
			d := filepath.Join(config, dir)
			require.NoError(t, os.Mkdir(d, 0o700))
			path := filepath.Join(d, "123.log")
			prev := filepath.Join(d, "123.1.log")
			require.NoError(t, os.WriteFile(path, []byte("one\ntwo\n"), 0o600))
			require.NoError(t, os.WriteFile(prev, []byte("old\n"), 0o600))

			w, closeLog, err := openAgentLog(path, 4)
			require.NoError(t, err)
			_, err = w.Write([]byte("new\n"))
			closeLog()
			require.NoError(t, err)

			if dir == "agent-logs" {
				require.Equal(t, "one\n", readLog(t, prev))
				require.Equal(t, "new\n", readLog(t, path))
			} else {
				require.Equal(t, "old\n", readLog(t, prev))
				require.Equal(t, "one\ntwo\nnew\n", readLog(t, path))
			}
		})
	}
}

func TestRotatingLogWriterRetriesRenameUntilClosed(t *testing.T) {
	dir := t.TempDir()
	path, prev := filepath.Join(dir, "1.log"), filepath.Join(dir, "1.1.log")
	require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o600))
	w, err := openRotatingLogWriter(path, 4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	// Force rename to fail, even on platforms that allow renaming open files.
	require.NoError(t, os.Mkdir(prev, 0o700))
	_, err = w.Write([]byte("new\n"))
	require.Error(t, err)
	require.Equal(t, "old\n", readLog(t, path))
	require.NoError(t, os.Remove(prev))

	// The failed rotation closed our handle. Don't rename another file
	// that has taken its place while the writer is waiting to retry.
	saved := filepath.Join(dir, "saved")
	require.NoError(t, os.Rename(path, saved))
	require.NoError(t, os.WriteFile(path, []byte("other\n"), 0o600))
	_, err = w.Write([]byte("new\n"))
	require.Error(t, err)
	require.Equal(t, "other\n", readLog(t, path))
	require.NoFileExists(t, prev)
	require.NoError(t, os.Rename(saved, path))

	_, err = w.Write([]byte("too long\n"))
	require.Error(t, err)
	_, err = w.Write([]byte("new\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	_, err = w.Write([]byte("end\n"))
	require.ErrorIs(t, err, os.ErrClosed)
	require.Equal(t, "old\n", readLog(t, prev))
	require.Equal(t, "new\n", readLog(t, path))
}

func TestRotatingLogWriterSharedBySessions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1.log")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	// Two generations of 50 four-byte records.
	w, err := openRotatingLogWriter(path, 200)
	require.NoError(t, err)
	var wg sync.WaitGroup
	var want []string
	for i := range 100 {
		line := fmt.Sprintf("%03d", i)
		want = append(want, line)
		wg.Go(func() { log.New(w, "", 0).Print(line) })
	}
	wg.Wait()
	require.NoError(t, w.Close())

	prev := readLog(t, filepath.Join(dir, "1.1.log"))
	active := readLog(t, path)
	require.Len(t, prev, 200)
	require.Len(t, active, 200)
	require.ElementsMatch(t, want, strings.Fields(prev+active))
}
