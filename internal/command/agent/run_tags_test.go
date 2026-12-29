package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The background agent must not report the agent, CI or prompt state of
// whichever command happened to start it.
func TestDaemonRunTags(t *testing.T) {
	require.Equal(t, map[string]string{"operator": "daemon"}, daemonRunTags())
}
