package launch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/scanner"
)

func TestExecInitCommandRetriesWhenRequested(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "attempts")
	script := filepath.Join(dir, "command")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho x >> \"$1\"\n[ \"$(wc -l < \"$1\")\" -ge 2 ]\n"), 0o700))

	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	err := execInitCommandWithLookPath(ctx, dir, scanner.InitCommand{
		Command:  "command",
		Args:     []string{marker},
		Attempts: 2,
	}, func(string) (string, error) { return script, nil })
	require.NoError(t, err)

	contents, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "x\nx\n", string(contents))
}

func TestExecInitCommandReportsMissingExecutableBeforeRunning(t *testing.T) {
	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	err := execInitCommandWithLookPath(ctx, t.TempDir(), scanner.InitCommand{Command: "missing"}, func(string) (string, error) {
		return "", errors.New("not found")
	})
	require.EqualError(t, err, "missing not found in $PATH - make sure app dependencies are installed and try again")
}

func TestExecInitCommandReportsFailureWithCommandOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "command")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho stdout-message\necho stderr-message >&2\nexit 7\n"), 0o700))

	io, _, out, errOut := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	err := execInitCommandWithLookPath(ctx, dir, scanner.InitCommand{
		Command:     "command",
		Description: "Running project command",
	}, func(string) (string, error) { return script, nil })
	require.ErrorContains(t, err, "failed running")
	require.Contains(t, out.String(), "Running project command")
	require.Contains(t, out.String(), "stdout-message")
	require.Contains(t, errOut.String(), "stderr-message")
}

func TestExecInitCommandRunsFromWorkingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}

	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "working-directory")
	script := filepath.Join(t.TempDir(), "command")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\npwd > \"$1\"\n"), 0o700))

	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	err := execInitCommandWithLookPath(ctx, dir, scanner.InitCommand{
		Command: "command",
		Args:    []string{marker},
	}, func(string) (string, error) { return script, nil })
	require.NoError(t, err)

	contents, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, dir+"\n", string(contents))
}
