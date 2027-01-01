//go:build !production

package buildinfo

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDevelopmentBuildTime(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	info, err := os.Stat(executable)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, date string
		want       time.Time
	}{
		{"unstamped executable", "<date>", info.ModTime().UTC().Truncate(time.Second)},
		{"explicit build date", "2026-12-01T12:34:56Z", time.Date(2026, 12, 1, 12, 34, 56, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previousDate, previousTime := buildDate, cachedBuildTime
			t.Cleanup(func() { buildDate, cachedBuildTime = previousDate, previousTime })
			buildDate = tc.date
			require.NoError(t, loadBuildTime())
			require.Equal(t, tc.want, BuildTime())
		})
	}
}
