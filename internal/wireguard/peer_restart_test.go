package wireguard

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/gofrs/flock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/wg"
)

func TestCreatedPeerSurvivesRestartAfterSaveRetry(t *testing.T) {
	const ip = "fdaa:0:1::100"
	if dir := os.Getenv("FLYCTL_TEST_PEER_RESTART_DIR"); dir != "" {
		ctx := state.WithConfigDirectory(context.Background(), dir)
		viper.SetConfigFile(state.ConfigFile(ctx))
		require.NoError(t, viper.ReadInConfig())
		client := &mock.Client{GenqClientFunc: addPeerGenq(t, func(context.Context, string, string, string, string, string) (*fly.CreatedWireGuardPeer, error) {
			t.Fatal("fresh process attempted a second registration")
			return nil, nil
		})}
		got, err := StateForOrg(ctx, client, "org-id", "demo", "iad", "peer", false, "")
		require.NoError(t, err)
		require.NotEmpty(t, got.LocalPrivate)
		require.Equal(t, os.Getenv("FLYCTL_TEST_PEER_KEY_HASH"), fmt.Sprintf("%x", sha256.Sum256([]byte(got.LocalPrivate))))

		return
	}
	dir := t.TempDir()
	t.Chdir(dir)
	viper.Reset()
	t.Cleanup(viper.Reset)
	ctx := state.WithConfigDirectory(context.Background(), dir)
	require.NoError(t, config.SetWireGuardState(state.ConfigFile(ctx), wg.States{}))
	creates, validations := 0, 0
	client := &mock.Client{
		GenqClientFunc: addPeerGenq(t, func(context.Context, string, string, string, string, string) (*fly.CreatedWireGuardPeer, error) {
			creates++
			return &fly.CreatedWireGuardPeer{Peerip: ip}, nil
		}),
		ValidateWireGuardPeersFunc: func(_ context.Context, ips []string) ([]string, error) {
			validations++
			require.Equal(t, []string{ip}, ips)
			return nil, nil
		},
	}

	lock := flock.New(filepath.Join(dir, "flyctl.config.lock"))
	require.NoError(t, lock.RLock())
	_, err := StateForOrg(ctx, client, "org-id", "demo", "iad", "peer", false, "")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	err = PruneInvalidPeers(ctx, client)
	require.NoError(t, lock.Unlock())
	require.ErrorIs(t, err, context.DeadlineExceeded)

	st, err := GetWireGuardState()
	require.NoError(t, err)
	require.NotNil(t, st["demo"])
	require.NoError(t, PruneInvalidPeers(ctx, client))
	require.Equal(t, 1, creates)
	require.NoError(t, lock.RLock())
	err = PruneInvalidPeers(ctx, client)
	require.NoError(t, lock.Unlock())
	require.NoError(t, err)
	require.Equal(t, 3, validations)

	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command(exe, "-test.run", "^TestCreatedPeerSurvivesRestartAfterSaveRetry$")
	cmd.Env = append(os.Environ(), "FLYCTL_TEST_PEER_RESTART_DIR="+dir, fmt.Sprintf("FLYCTL_TEST_PEER_KEY_HASH=%x", sha256.Sum256([]byte(st["demo"].LocalPrivate))))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restart: %v\n%s", err, out)
	}
}
