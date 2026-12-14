package imgsrc

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

func depotProgressContext(t *testing.T) context.Context {
	flags := pflag.NewFlagSet("deploy", pflag.ContinueOnError)
	flags.String("depot", "auto", "")

	return flag.NewContext(t.Context(), flags)
}

func TestDepotProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streams, _, stdout, stderr := iostreams.Test()
		var p DepotProgress
		ctx := depotProgressContext(t)
		stage, stop := p.start(ctx, streams)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		require.Contains(t, stderr.String(), "Requesting a Depot build... (30s elapsed)\nTo use Docker instead, retry with --depot=false.\n")
		stage("Waiting for a Depot worker...")
		time.Sleep(20 * time.Second)
		stage("Connecting to the Depot worker...")
		time.Sleep(11 * time.Second)
		stop()
		require.Contains(t, stderr.String(), "Connecting to the Depot worker... (1m0s elapsed)")
		require.Equal(t, 1, strings.Count(stderr.String(), "--depot=false"))
		require.Empty(t, stdout.String())
		before := stderr.String()
		time.Sleep(time.Minute)
		require.Equal(t, before, stderr.String())
	})
}

func TestDepotProgressRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streams, _, _, stderr := iostreams.Test()
		var p DepotProgress
		ctx := depotProgressContext(t)
		_, stop := p.start(ctx, streams)
		time.Sleep(20 * time.Second)
		stop()
		time.Sleep(time.Minute) // Time spent building does not count toward the wait.
		require.Equal(t, "Setting up a Depot builder...\n", stderr.String())
		stage, stop := p.start(ctx, streams)
		stage("Waiting for a Depot worker...")
		time.Sleep(11 * time.Second)
		stop()
		require.Contains(t, stderr.String(), "Waiting for a Depot worker... (30s elapsed)\nTo use Docker instead, retry with --depot=false.")
	})
}

func TestDepotProgressCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streams, _, _, stderr := iostreams.Test()
		var p DepotProgress
		ctx, cancel := context.WithCancel(depotProgressContext(t))
		stage, stop := p.start(ctx, streams)
		time.Sleep(29 * time.Second)
		cancel()
		time.Sleep(time.Minute)
		stage("late response")
		stop()
		require.Equal(t, "Setting up a Depot builder...\n", stderr.String())
	})
}

func TestDepotWaitHint(t *testing.T) {
	flags := pflag.NewFlagSet("build", pflag.ContinueOnError)
	ctx := flag.NewContext(t.Context(), flags)
	flags.String("depot", "true", "")
	flags.String("image", "", "")
	flags.Bool("build-only", true, "")
	require.Contains(t, depotWaitHint(ctx), "--depot=false")
	require.NotContains(t, depotWaitHint(ctx), "--image")

	run := pflag.NewFlagSet("run", pflag.ContinueOnError)
	run.Bool("build-depot", true, "")
	require.Contains(t, depotWaitHint(flag.NewContext(t.Context(), run)), "--build-depot=false")
}
