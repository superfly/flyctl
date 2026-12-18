package wireguard

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gofrs/flock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/wg"
	"golang.org/x/sync/errgroup"
)

func TestStateForOrgChecksSavedPeerOrganization(t *testing.T) {
	for _, savedOrg := range []string{"personal", "", "personal-b"} {
		t.Run("saved_org="+savedOrg, func(t *testing.T) {
			t.Chdir(t.TempDir())
			viper.Reset()
			t.Cleanup(viper.Reset)
			ctx := state.WithConfigDirectory(context.Background(), t.TempDir())
			// The legacy key for personal on network b is also the key for
			// canonical org personal-b on the default network.
			saved := &wg.WireGuardState{Org: savedOrg, Name: "saved-peer", Region: "iad"}
			viper.Set(flyctl.ConfigWireGuardState, wg.States{"personal-b": saved})
			creates := 0
			client := &mock.Client{GenqClientFunc: addPeerGenq(t, func(_ context.Context, orgID, region, name, pubkey, network string) (*fly.CreatedWireGuardPeer, error) {
				creates++
				require.Equal(t, "org-b", orgID)
				require.Empty(t, network)
				return &fly.CreatedWireGuardPeer{Peerip: "fdaa:0:2::100"}, nil
			})}
			got, err := StateForOrg(ctx, client, "org-b", "personal-b", "iad", "fresh-peer", false, "")
			require.NoError(t, err)
			require.Equal(t, "personal-b", got.Org)
			if savedOrg == "personal-b" {
				require.Equal(t, saved, got)
				require.Zero(t, creates)
				return
			}
			require.Equal(t, 1, creates)
			require.Equal(t, "fresh-peer", got.Name)
			// A restarted agent must reuse the replacement, not register again.
			viper.Reset()
			viper.SetConfigFile(state.ConfigFile(ctx))
			require.NoError(t, viper.ReadInConfig())
			reloaded, err := StateForOrg(ctx, client, "org-b", "personal-b", "iad", "unused", false, "")
			require.NoError(t, err)
			require.Equal(t, got, reloaded)
			require.Equal(t, 1, creates)
		})
	}
}

func TestPruneInvalidPeers(t *testing.T) {
	setup := func(t *testing.T, states wg.States) context.Context {
		t.Helper()
		t.Chdir(t.TempDir())
		viper.Reset()
		t.Cleanup(viper.Reset)
		if states != nil {
			viper.Set(flyctl.ConfigWireGuardState, states)
		}

		return state.WithConfigDirectory(context.Background(), t.TempDir())
	}
	peer := func(ip string) *wg.WireGuardState {
		return &wg.WireGuardState{Org: "org", Name: "interactive-test", Region: "iad", Peer: fly.CreatedWireGuardPeer{Peerip: ip}}
	}

	for name, states := range map[string]wg.States{"no state": nil, "empty state": {}} {
		t.Run("asks nothing with "+name, func(t *testing.T) {
			ctx := setup(t, states)
			client := &mock.Client{ValidateWireGuardPeersFunc: func(context.Context, []string) ([]string, error) {
				t.Fatal("asked web to validate no peers")

				return nil, nil
			}}

			require.NoError(t, PruneInvalidPeers(ctx, client))
			require.NoFileExists(t, state.ConfigFile(ctx), "nothing changed, so nothing to save")

			rejected, err := InvalidPeers(ctx, client)
			require.NoError(t, err)
			require.Empty(t, rejected)
		})
	}

	t.Run("leaves config alone when all saved peers are valid", func(t *testing.T) {
		ctx := setup(t, wg.States{"org-a": peer("fdaa:0:1::100")})
		var asked []string
		client := &mock.Client{ValidateWireGuardPeersFunc: func(_ context.Context, peerIPs []string) ([]string, error) {
			asked = peerIPs
			return nil, nil
		}}

		require.NoError(t, PruneInvalidPeers(ctx, client))
		require.Equal(t, []string{"fdaa:0:1::100"}, asked)
		require.NoFileExists(t, state.ConfigFile(ctx))
	})

	t.Run("drops the peers web no longer knows", func(t *testing.T) {
		ctx := setup(t, wg.States{"org-a": peer("fdaa:0:1::100"), "org-b": peer("fdaa:0:2::100")})
		var asked []string
		client := &mock.Client{ValidateWireGuardPeersFunc: func(_ context.Context, peerIPs []string) ([]string, error) {
			asked = peerIPs

			return []string{"fdaa:0:2::100"}, nil
		}}

		require.NoError(t, PruneInvalidPeers(ctx, client))

		require.ElementsMatch(t, []string{"fdaa:0:1::100", "fdaa:0:2::100"}, asked)
		left, err := GetWireGuardState()
		require.NoError(t, err)
		require.Len(t, left, 1)
		require.Contains(t, left, "org-a")
	})

	t.Run("prunes while sessions register peers", func(t *testing.T) {
		const rejected = "fdaa:0:bad::1"
		const registrations = 16
		ctx := setup(t, wg.States{"bad": peer(rejected)})
		var group errgroup.Group
		client := &mock.Client{ValidateWireGuardPeersFunc: func(_ context.Context, ips []string) ([]string, error) {
			require.Equal(t, []string{rejected}, ips)
			group.Go(func() error {
				for i := range registrations {
					org := fmt.Sprintf("org-%d", i)
					if err := setWireGuardStateForOrg(ctx, org, "", peer(fmt.Sprintf("fdaa:0:%x::1", i+1))); err != nil {
						return err
					}
				}

				return nil
			})

			return []string{rejected}, nil
		}}

		pruneErr := PruneInvalidPeers(ctx, client)
		require.NoError(t, group.Wait())
		require.NoError(t, pruneErr)

		live, err := GetWireGuardState()
		require.NoError(t, err)
		require.Len(t, live, registrations)
		require.NotContains(t, live, "bad")
		viper.Reset()
		viper.SetConfigFile(state.ConfigFile(ctx))
		require.NoError(t, viper.ReadInConfig())
		saved, err := GetWireGuardState()
		require.NoError(t, err)
		require.Equal(t, live, saved)
	})

	t.Run("keeps a peer registered during validation", func(t *testing.T) {
		ctx := setup(t, wg.States{"old": peer("fdaa:0:1::100")})
		lock := flock.New(filepath.Join(flyctl.ConfigDir(), "flyctl.config.lock"))
		client := &mock.Client{ValidateWireGuardPeersFunc: func(_ context.Context, ips []string) ([]string, error) {
			require.Equal(t, []string{"fdaa:0:1::100"}, ips)
			replacement := peer(ips[0])
			replacement.LocalPublic = "replacement-key"
			require.NoError(t, setWireGuardStateForOrg(ctx, "old", "", replacement))
			require.NoError(t, lock.RLock())
			t.Cleanup(func() { require.NoError(t, lock.Unlock()) })

			return ips, nil
		}}
		require.NoError(t, PruneInvalidPeers(ctx, client))
		viper.Reset()
		viper.SetConfigFile(state.ConfigFile(ctx))
		require.NoError(t, viper.ReadInConfig())
		left, err := GetWireGuardState()
		require.NoError(t, err)
		require.Len(t, left, 1)
		require.Contains(t, left, "old")
		require.Equal(t, "replacement-key", left["old"].LocalPublic)
	})

	t.Run("retries a failed save in the same process", func(t *testing.T) {
		const rejected = "fdaa:0:2::100"
		states := wg.States{"good": peer("fdaa:0:1::100"), "bad": peer(rejected)}
		ctx := setup(t, states)
		require.NoError(t, config.SetWireGuardState(state.ConfigFile(ctx), states))
		client := &mock.Client{ValidateWireGuardPeersFunc: func(_ context.Context, ips []string) ([]string, error) {
			if slices.Contains(ips, rejected) {
				return []string{rejected}, nil
			}
			return nil, nil
		}}

		lock := flock.New(filepath.Join(flyctl.ConfigDir(), "flyctl.config.lock"))
		require.NoError(t, lock.RLock())
		err := PruneInvalidPeers(ctx, client)
		require.NoError(t, lock.Unlock())
		require.ErrorIs(t, err, context.DeadlineExceeded)

		require.NoError(t, PruneInvalidPeers(ctx, client))
		viper.Reset()
		viper.SetConfigFile(state.ConfigFile(ctx))
		require.NoError(t, viper.ReadInConfig())
		left, err := GetWireGuardState()
		require.NoError(t, err)
		require.Len(t, left, 1)
		require.Contains(t, left, "good")
	})

	t.Run("InvalidPeers reports them and leaves the saved state alone", func(t *testing.T) {
		ctx := setup(t, wg.States{"org-a": peer("fdaa:0:1::100"), "org-b": peer("fdaa:0:2::100")})
		client := &mock.Client{ValidateWireGuardPeersFunc: func(context.Context, []string) ([]string, error) {
			return []string{"fdaa:0:2::100"}, nil
		}}

		rejected, err := InvalidPeers(ctx, client)

		require.NoError(t, err)
		require.Equal(t, []string{"fdaa:0:2::100"}, rejected)
		left, err := GetWireGuardState()
		require.NoError(t, err)
		require.Len(t, left, 2)
		require.NoFileExists(t, state.ConfigFile(ctx))
	})
}
