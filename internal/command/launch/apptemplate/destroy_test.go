package apptemplate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func destroyContext(t *testing.T, yes bool, found *appIdentity) (context.Context, *pflag.FlagSet, *bytes.Buffer) {
	t.Helper()
	ios, _, _, errOut := iostreams.Test()
	ctx := iostreams.NewContext(state.WithConfigDirectory(context.Background(), t.TempDir()), ios)
	flags := pflag.NewFlagSet("destroy", pflag.ContinueOnError)
	flags.Bool("yes", yes, "")
	ctx = flagctx.NewContext(ctx, flags)

	saved := lookupApp
	t.Cleanup(func() { lookupApp = saved })
	lookupApp = func(context.Context, string) (*appIdentity, error) { return found, nil }

	return ctx, flags, errOut
}

func writeRecord(t *testing.T, ctx context.Context, name string, rec Record) string {
	t.Helper()
	path, err := recordPath(ctx, name)
	require.NoError(t, err)
	rec.Created = time.Now().UTC()
	require.NoError(t, saveRecord(path, &rec))

	return path
}

func readRecord(t *testing.T, path string) Record {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var rec Record
	require.NoError(t, json.Unmarshal(data, &rec))

	return rec
}

func fakeDestroyFly(t *testing.T, failOn string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake fly is a shell script")
	}
	fake := t.TempDir()
	args := filepath.Join(fake, "args")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> '%s'\nif [ \"$1 $2\" = '%s' ]; then exit 1; fi\nexit 0\n", args, failOn)
	require.NoError(t, os.WriteFile(filepath.Join(fake, "fly"), []byte(script), 0o755))
	saved := executable
	t.Cleanup(func() { executable = saved })
	executable = func() (string, error) { return filepath.Join(fake, "fly"), nil }

	return args
}

func TestDestroyRecordOfMissingApp(t *testing.T) {
	ctx, flags, errOut := destroyContext(t, false, nil)
	path := writeRecord(t, ctx, "example-abcd", Record{App: "example-abcd", Org: "personal", Template: "example", Target: "machine"})

	require.ErrorContains(t, Destroy(ctx, "example-abcd"), "--yes flag must be specified")
	assert.FileExists(t, path)

	require.NoError(t, flags.Set("yes", "true"))
	require.NoError(t, Destroy(ctx, "example-abcd"))
	assert.Contains(t, errOut.String(), "the app example-abcd: already gone")
	assert.NoFileExists(t, path)
}

func TestDestroyRefusesAnotherApp(t *testing.T) {
	args := fakeDestroyFly(t, "")
	cases := map[string]struct {
		rec   Record
		found *appIdentity
		want  string
	}{
		"record of another app": {Record{App: "other-abcd", Org: "acme", AppID: 42}, &appIdentity{ID: 42, Org: "acme"}, `is a record of "other-abcd", not "example-abcd"`},
		"app made again":        {Record{App: "example-abcd", Org: "acme", AppID: 42}, &appIdentity{ID: 43, Org: "acme"}, "isn't the one the launch made"},
		"app in another org":    {Record{App: "example-abcd", Org: "acme", AppID: 42}, &appIdentity{ID: 42, Org: "other"}, "isn't the one the launch made"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _, _ := destroyContext(t, true, tc.found)
			tc.rec.Postgres = "cluster1"
			path := writeRecord(t, ctx, "example-abcd", tc.rec)

			assert.ErrorContains(t, Destroy(ctx, "example-abcd"), tc.want)
			assert.FileExists(t, path)
			assert.NoFileExists(t, args)
		})
	}
}

func TestDestroyKeepsOnlyWhatFailed(t *testing.T) {
	ctx, _, _ := destroyContext(t, true, &appIdentity{ID: 42, Org: "acme"})
	path := writeRecord(t, ctx, "example-abcd", Record{App: "example-abcd", Org: "acme", AppID: 42, Target: "machine", Postgres: "cluster1", Storage: "example-abcd-files"})

	args := fakeDestroyFly(t, "mpg destroy")
	assert.ErrorContains(t, Destroy(ctx, "example-abcd"), "couldn't destroy [the Postgres cluster cluster1]")
	rec := readRecord(t, path)
	assert.Empty(t, rec.Storage)
	assert.Equal(t, "cluster1", rec.Postgres)

	require.NoError(t, os.Remove(args))
	args = fakeDestroyFly(t, "")
	require.NoError(t, Destroy(ctx, "example-abcd"))
	ran, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.Equal(t, "mpg destroy cluster1 --yes\napps destroy example-abcd --yes\n", string(ran))
	assert.NoFileExists(t, path)
}

func TestDestroyRemovesOnlyItsWorkCopy(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "tmp")
	require.NoError(t, os.Mkdir(tmp, 0o700))
	t.Setenv("TMPDIR", tmp)
	fakeDestroyFly(t, "")

	outside := filepath.Join(filepath.Dir(tmp), "outside")
	work := filepath.Join(tmp, "example-abcd-123")
	for _, dir := range []string{outside, work} {
		require.NoError(t, os.Mkdir(dir, 0o700))
	}

	for dir, kept := range map[string]bool{tmp + "/../outside": true, work: false} {
		ctx, _, _ := destroyContext(t, true, nil)
		writeRecord(t, ctx, "example-abcd", Record{App: "example-abcd", Org: "acme", Target: "machine", Dir: dir})
		require.NoError(t, Destroy(ctx, "example-abcd"))
		if kept {
			assert.DirExists(t, outside)
		} else {
			assert.NoDirExists(t, work)
		}
	}
}
