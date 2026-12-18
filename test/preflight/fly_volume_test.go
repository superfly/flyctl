//go:build integration
// +build integration

package preflight

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/test/preflight/testlib"
)

// testLogger adds timestamps to t.Logf().
// This would be helpful to find slow operations.
type testLogger struct {
	testing.TB
}

func (t testLogger) Logf(format string, args ...interface{}) {
	ts := time.Now().Format("15:04:05 ")
	t.TB.Logf(ts+format, args...)
}

func WithParallel(f func(*testing.T)) func(*testing.T) {
	return func(t *testing.T) {
		t.Parallel()
		f(t)
	}
}

func TestVolume(t *testing.T) {
	t.Run("Extend", WithParallel(testVolumeExtend))
	t.Run("List", WithParallel(testVolumeLs))
	t.Run("CreateFromDestroyedVolSnapshot", WithParallel(testVolumeCreateFromDestroyedVolSnapshot))
	t.Run("Fork", WithParallel(testVolumeFork))
}

func testVolumeExtend(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppMachines()

	f.WriteFlyToml(`
app = "%s"
primary_region = "%s"

[build]
	image = "nginx"

[mounts]
	source = "data"
	destination = "/data"
	`, appName, f.PrimaryRegion())

	f.Fly("deploy --buildkit --remote-only --ha=false")
	ml := f.WaitForMachineCount(appName, 1)

	f.Fly("volume extend %s --size 2 --app %s", ml[0].Config.Mounts[0].Volume, appName)
	require.EventuallyWithT(f, func(c *assert.CollectT) {
		vl := f.Collect(c).VolumeList(appName)
		if assert.NotEmpty(c, vl) {
			assert.Equal(c, 2, vl[0].SizeGb)
		}
	}, time.Minute, 2*time.Second)
}

// Leave room for app deletion when several polls run in sequence.
func volumePollTimeout(t *testing.T) time.Duration {
	t.Helper()
	const limit = 5 * time.Minute
	if deadline, ok := t.Deadline(); ok {
		remaining := time.Until(deadline) - 3*time.Minute
		require.Positive(t, remaining, "no time left for volume polling before cleanup")

		return min(limit, remaining)
	}

	return limit
}

func testVolumeLs(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppMachines()

	var kept *fly.Volume
	j := f.Fly("volume create test_keep --size 1 --app %s --region %s --yes --json", appName, f.PrimaryRegion())
	j.StdOutJSON(&kept)

	var destroyed *fly.Volume
	j = f.Fly("volume create test_destroy --size 1 --app %s --region %s --yes --json", appName, f.PrimaryRegion())
	j.StdOutJSON(&destroyed)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Zero(c, f.Collect(c).FlyAllowExitFailure("volume show %s --app %s --json", destroyed.ID, appName).ExitCode())
	}, time.Minute, 2*time.Second, "volume %s never became readable", destroyed.ID)

	// Now destroy a volume (remembering to specify the app name)
	f.Fly("volume destroy %s --yes --app %s", destroyed.ID, appName)

	// Deleted volumes shouldn't be shown by default
	assert.EventuallyWithT(f, func(t *assert.CollectT) {
		lsRes := f.Collect(t).Fly("volume ls --app %s --json", appName)
		var ls []*fly.Volume
		lsRes.StdOutJSON(&ls)
		if assert.Lenf(t, ls, 1, "volume %s is still visible", destroyed.ID) {
			assert.Equal(t, kept.ID, ls[0].ID)
		}
	}, volumePollTimeout(t), 10*time.Second)

	// Deleted volumes should be shown with --all.
	assert.EventuallyWithT(f, func(t *assert.CollectT) {
		lsAllRes := f.Collect(t).Fly("volume ls --all --app %s --json", appName)

		var lsAll []*fly.Volume
		lsAllRes.StdOutJSON(&lsAll)

		assert.Len(t, lsAll, 2)

		var lsAllIds []string
		for _, v := range lsAll {
			lsAllIds = append(lsAllIds, v.ID)
		}
		assert.Contains(t, lsAllIds, kept.ID)
		assert.Contains(t, lsAllIds, destroyed.ID)
	}, volumePollTimeout(t), 10*time.Second)
}

func testVolumeFork(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppMachines()

	var original *fly.Volume
	j := f.Fly("volume create foobar --json --app %s --region %s --yes", appName, f.PrimaryRegion())
	j.StdOutJSON(&original)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Zero(c, f.Collect(c).FlyAllowExitFailure("volume show %s --app %s --json", original.ID, appName).ExitCode())
	}, time.Minute, 2*time.Second, "volume %s never became readable", original.ID)

	var fork *fly.Volume
	j = f.Fly("volume fork --json --app %s --region %s %s", appName, f.PrimaryRegion(), original.ID)
	j.StdOutJSON(&fork)

	assert.NotEqual(t, original.Zone, fork.Zone, "forked volume should be in a different zone")
}

func testVolumeCreateFromDestroyedVolSnapshot(tt *testing.T) {
	t := testLogger{tt}

	// Keep the real test deadline visible to the harness during app cleanup.
	f := testlib.NewTestEnvFromEnv(tt)
	appName := f.CreateRandomAppMachines()
	createRes := f.Fly("volume create test_destroy --size 1 --app %s --region %s --yes --json", appName, f.PrimaryRegion())
	var vol *fly.Volume
	createRes.StdOutJSON(&vol)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Zero(c, f.Collect(c).FlyAllowExitFailure("volume show %s --app %s --json", vol.ID, appName).ExitCode())
	}, time.Minute, 2*time.Second, "volume %s never became readable", vol.ID)
	t.Logf("Start a machine under app %s", appName)
	f.Fly("m run --org %s -a %s -r %s -v %s:/data --build-remote-only nginx", f.OrgSlug(), appName, f.PrimaryRegion(), vol.ID)
	machine := f.WaitForMachineCount(appName, 1)[0]
	require.EventuallyWithT(f, func(c *assert.CollectT) {
		machines := f.Collect(c).MachinesList(appName)
		if assert.Len(c, machines, 1) {
			assert.Equal(c, "started", machines[0].State)
		}
	}, 1*time.Minute, 1*time.Second, "machine %s never started", machine.ID)

	// Keep the source Machine and its mount stable until the asynchronous
	// snapshot completes. Only the restore needs a deleted source volume.
	t.Logf("Snapshot volume %s on Machine %s", vol.ID, machine.ID)
	f.Fly("volume snapshot create %s --app %s --json", vol.ID, appName)
	var snapshot *fly.VolumeSnapshot
	lastSnapshotStatus := ""
	require.EventuallyWithT(f, func(c *assert.CollectT) {
		fc := f.Collect(c)
		lsRes := fc.Fly("volume snapshot ls %s --json --app %s", vol.ID, appName)
		var ls []*fly.VolumeSnapshot
		lsRes.StdOutJSON(&ls)
		currentSnapshotStatus := "not found"
		for _, s := range ls {
			if time.Since(s.CreatedAt) >= time.Hour {
				continue
			}

			currentSnapshotStatus = s.ID + ": " + s.Status
			if s.Status == "created" && s.ID != "" {
				snapshot = s
				break
			}
		}
		if currentSnapshotStatus != lastSnapshotStatus {
			fc.Logf("snapshot status: %s", currentSnapshotStatus)
			lastSnapshotStatus = currentSnapshotStatus
		}

		assert.NotNil(c, snapshot, "volume %s snapshot status: %s", vol.ID, currentSnapshotStatus)
	}, volumePollTimeout(tt), 5*time.Second, "snapshot never made it to created state")

	f.Fly("m destroy --force %s", machine.ID)
	require.EventuallyWithT(f, func(c *assert.CollectT) {
		fc := f.Collect(c)
		if !assert.Empty(c, fc.MachinesList(appName)) {
			return
		}
		// The volume can still be detaching after the Machine disappears.
		var current fly.Volume
		fc.Fly("volume show %s --app %s --json", vol.ID, appName).StdOutJSON(&current)
		assert.Equal(c, vol.ID, current.ID)
		assert.False(c, current.IsAttached())
	}, volumePollTimeout(tt), 2*time.Second, "volume %s never detached from machine %s", vol.ID, machine.ID)

	// Now destroy a volume (remembering to specify the app name)
	t.Logf("Destroy volume %s", vol.ID)
	f.Fly("volume destroy %s --yes --app %s", vol.ID, appName)

	require.EventuallyWithT(f, func(t *assert.CollectT) {
		var ls []*fly.Volume

		j := f.Collect(t).Fly("volume ls --app %s --all --json", appName)
		j.StdOutJSON(&ls)
		if assert.Len(t, ls, 1) {
			assert.Contains(t, []string{"scheduling_destroy", "pending_destroy", "destroying", "destroyed"}, ls[0].State)
		}
	}, volumePollTimeout(tt), 10*time.Second, "volume %s never made it to a destroy state", vol.ID)

	ls := f.Fly("volume snapshot ls %s --json --app %s", vol.ID, appName)
	var snapshots2 []*fly.VolumeSnapshot
	ls.StdOutJSON(&snapshots2)
	// A later snapshot must not change which one this test restores.
	index := slices.IndexFunc(snapshots2, func(s *fly.VolumeSnapshot) bool { return s.ID == snapshot.ID })
	require.NotEqual(f, -1, index, "snapshot %s missing after volume deletion", snapshot.ID)
	require.Equal(f, snapshot.Size, snapshots2[index].Size)
	require.Equal(f, snapshot.CreatedAt, snapshots2[index].CreatedAt)

	t.Logf("Create volume from %s", snapshot.ID)
	f.Fly("volume create test --size 1 --app %s --region %s --yes --json --snapshot-id %s", appName, f.PrimaryRegion(), snapshot.ID)

	assert.EventuallyWithT(f, func(t *assert.CollectT) {
		var ls []*fly.Volume
		j := f.Collect(t).Fly("volume ls --app %s --json", appName)
		j.StdOutJSON(&ls)

		if assert.Len(t, ls, 1) {
			assert.Equal(t, "created", ls[0].State)
		}
	}, volumePollTimeout(tt), 10*time.Second, "final volume %s never made it to created state", vol.ID)
}
