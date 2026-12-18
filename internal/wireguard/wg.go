package wireguard

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/pkg/errors"
	"github.com/spf13/viper"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/terminal"
	"github.com/superfly/flyctl/wg"
	"golang.org/x/crypto/curve25519"
)

var cleanDNSPattern = regexp.MustCompile(`[^a-zA-Z0-9\\-]`)

type WebClient interface {
	ValidateWireGuardPeers(ctx context.Context, peerIPs []string) (invalid []string, err error)
}

func generatePeerName(ctx context.Context, apiClient flyutil.Client) (string, error) {
	user, err := apiClient.GetCurrentUser(ctx)
	if err != nil {
		return "", err
	}
	emailSlug := cleanDNSPattern.ReplaceAllString(user.Email, "-")

	host, err := os.Hostname()
	if err != nil {
		host = "unknown-host"
	}
	hostSlug := cleanDNSPattern.ReplaceAllString(strings.Split(host, ".")[0], "-")

	name := fmt.Sprintf("%s-%s-%s", hostSlug, emailSlug, ulid.Make())

	return name, nil
}

// StateForOrg returns the WireGuard state for the org identified by its
// GraphQL ID and slug, creating a peer when none is cached. A non-nil
// state alongside an error means registration succeeded but saving failed.
func StateForOrg(ctx context.Context, apiClient flyutil.Client, orgID, orgSlug string, regionCode string, name string, reestablish bool, network string) (*wg.WireGuardState, error) {
	state, err := getWireGuardStateForOrg(orgSlug, network)
	if err != nil {
		return nil, err
	}
	// Saved keys join org and network with a dash, so a peer saved for one
	// org can sit under another org's key. Only reuse a peer saved for this org.
	if state != nil && state.Org != orgSlug {
		state = nil
	}
	if state != nil && !reestablish && (regionCode == "" || state.Region == regionCode) {
		return state, nil
	}

	terminal.Debugf("Can't find matching WireGuard configuration; creating new one\n")

	stateb, err := create(ctx, apiClient, orgID, orgSlug, regionCode, name, network, "interactive", agentPeer)
	if err != nil {
		return nil, err
	}

	return stateb, setWireGuardStateForOrg(ctx, orgSlug, network, stateb)
}

// Create registers a new peer. Its handshakes need a preshared key as well
// as its private key: the API generates one and returns it this once, in the
// state's PresharedKey. The agent's own peers are created this way too.
func Create(apiClient flyutil.Client, orgID, orgSlug, regionCode, name, network string, namePrefix string) (*wg.WireGuardState, error) {
	return create(context.Background(), apiClient, orgID, orgSlug, regionCode, name, network, namePrefix, manualPeer)
}

// CreateWithoutPresharedKey is Create for a peer with no preshared key, as
// every peer was before. It's for `fly wireguard create --preshared-key=false`.
func CreateWithoutPresharedKey(apiClient flyutil.Client, orgID, orgSlug, regionCode, name, network string, namePrefix string) (*wg.WireGuardState, error) {
	return create(context.Background(), apiClient, orgID, orgSlug, regionCode, name, network, namePrefix, legacyPeer)
}

type peerKind int

const (
	manualPeer peerKind = iota
	legacyPeer          // explicitly requested without a preshared key
	agentPeer
)

func create(ctx context.Context, apiClient flyutil.Client, orgID, orgSlug, regionCode, name, network string, namePrefix string, kind peerKind) (*wg.WireGuardState, error) {
	var (
		err error
		rx  = regexp.MustCompile(`^[a-zA-Z0-9\\-]+$`)
	)

	if name == "" {
		n, err := generatePeerName(ctx, apiClient)
		if err != nil {
			return nil, err
		}

		name = fmt.Sprintf("%s-%s", namePrefix, n)
	}

	if regionCode == "" {
		regionCode = os.Getenv("FLYCTL_WG_REGION")
	}

	if regionCode == "" {
		region, err := apiClient.ClosestWireguardGatewayRegion(ctx)
		if err != nil {
			return nil, err
		}
		regionCode = region.Code
	}

	if !rx.MatchString(name) {
		return nil, errors.New("name must consist solely of letters, numbers, and the dash character")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if kind == agentPeer {
		// Registration returns the preshared key only once. Give an in-flight
		// mutation time to finish after a disconnect, without replaying it
		// or letting a stalled response hold the agent lock indefinitely.
		deadline := time.Now().Add(30 * time.Second)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(fly.WithoutHTTPRetries(context.WithoutCancel(ctx)), deadline)
		defer cancel()
	}

	fmt.Printf("Creating WireGuard peer \"%s\" in region \"%s\" for organization %s\n", name, regionCode, orgSlug)

	pubkey, privatekey := C25519pair()

	if kind != legacyPeer {
		resp, err := gql.AddWireGuardPeerWithPresharedKey(ctx, apiClient.GenqClient(), orgID, regionCode, name, pubkey, network)
		if err != nil {
			return nil, err
		}

		peer := resp.AddWireGuardPeer
		if peer.PresharedKey == "" {
			// The gateway would have none either, so the peer would
			// work, but not as the one that was asked for.
			return nil, fmt.Errorf("peer %q was created, but the API returned no preshared key for it; remove it with 'fly wireguard remove %s %s'", name, orgSlug, name)
		}

		return &wg.WireGuardState{
			Name:         name,
			Region:       regionCode,
			Org:          orgSlug,
			LocalPublic:  pubkey,
			LocalPrivate: privatekey,
			Peer: fly.CreatedWireGuardPeer{
				Peerip:     peer.Peerip,
				Endpointip: peer.Endpointip,
				Pubkey:     peer.Pubkey,
			},
			PresharedKey: peer.PresharedKey,
		}, nil
	}

	data, err := apiClient.CreateWireGuardPeer(ctx, orgID, regionCode, name, pubkey, network)
	if err != nil {
		return nil, err
	}

	return &wg.WireGuardState{
		Name:         name,
		Region:       regionCode,
		Org:          orgSlug,
		LocalPublic:  pubkey,
		LocalPrivate: privatekey,
		Peer:         *data,
	}, nil
}

func C25519pair() (string, string) {
	var private [32]byte
	_, err := rand.Read(private[:])
	if err != nil {
		panic(fmt.Sprintf("reading from random: %s", err))
	}

	public, err := curve25519.X25519(private[:], curve25519.Basepoint)
	if err != nil {
		panic(fmt.Sprintf("can't mult: %s", err))
	}

	return base64.StdEncoding.EncodeToString(public),
		base64.StdEncoding.EncodeToString(private[:])
}

// flyctl loads one config per process. A newly registered peer's private key
// lives only in memory until the first successful save.
var (
	peerStateMu     sync.Mutex
	peerSavePending bool
)

func GetWireGuardState() (wg.States, error) {
	peerStateMu.Lock()
	defer peerStateMu.Unlock()
	return getWireGuardStateLocked()
}

func getWireGuardStateLocked() (wg.States, error) {
	states := wg.States{}

	if err := viper.UnmarshalKey(flyctl.ConfigWireGuardState, &states); err != nil {
		return nil, errors.Wrap(err, "invalid wireguard state")
	}

	return states, nil
}

func getWireGuardStateForOrg(orgSlug string, network string) (*wg.WireGuardState, error) {
	states, err := GetWireGuardState()
	if err != nil {
		return nil, err
	}

	sk := orgSlug
	if network != "" {
		sk = fmt.Sprintf("%s-%s", orgSlug, network)
	}

	return states[sk], nil
}

func saveWireGuardStateLocked(ctx context.Context, s wg.States) error {
	configPath := state.ConfigFile(ctx)
	if err := config.SetWireGuardState(configPath, s); err != nil {
		return errors.Wrap(err, "error saving config file")
	}

	peerSavePending = false

	return nil
}

func setWireGuardStateForOrg(ctx context.Context, orgSlug, network string, s *wg.WireGuardState) error {
	peerStateMu.Lock()
	defer peerStateMu.Unlock()
	states, err := getWireGuardStateLocked()
	if err != nil {
		return err
	}

	sk := orgSlug
	if network != "" {
		sk = fmt.Sprintf("%s-%s", orgSlug, network)
	}

	states[sk] = s

	viper.Set(flyctl.ConfigWireGuardState, states)
	peerSavePending = true

	return saveWireGuardStateLocked(ctx, states)
}

// InvalidPeers returns the IPs of the saved peers web no longer knows. It
// leaves the saved state alone.
func InvalidPeers(ctx context.Context, apiClient WebClient) ([]string, error) {
	_, invalid, err := invalidPeers(ctx, apiClient)

	return invalid, err
}

func invalidPeers(ctx context.Context, apiClient WebClient) (wg.States, []string, error) {
	state, err := GetWireGuardState()
	if err != nil {
		return nil, nil, nil
	}

	peerIPs := make([]string, 0, len(state))
	for _, peer := range state {
		peerIPs = append(peerIPs, peer.Peer.Peerip)
	}
	if len(peerIPs) == 0 {
		return nil, nil, nil
	}

	invalid, err := apiClient.ValidateWireGuardPeers(ctx, peerIPs)

	return state, invalid, err
}

func PruneInvalidPeers(ctx context.Context, apiClient WebClient) error {
	validated, invalidPeerIPs, err := invalidPeers(ctx, apiClient)
	if err != nil || validated == nil {
		return err
	}

	peerStateMu.Lock()
	defer peerStateMu.Unlock()
	if len(invalidPeerIPs) == 0 && !peerSavePending {
		return nil
	}
	// Registration can finish while the API is validating the previous snapshot.
	peers, err := getWireGuardStateLocked()
	if err != nil {
		return err
	}

	before := len(peers)
	for _, invalidPeerIP := range invalidPeerIPs {
		for orgSlug, peer := range validated {
			if peer.Peer.Peerip != invalidPeerIP {
				continue
			}
			current := peers[orgSlug]
			if current != nil && current.Peer.Peerip == invalidPeerIP && current.LocalPublic == peer.LocalPublic {
				terminal.Debugf("removing invalid peer %s for organization %s", invalidPeerIP, orgSlug)
				delete(peers, orgSlug)
			}
		}
	}

	if len(peers) == before && !peerSavePending {
		return nil
	}

	// Keep rejected peers visible to the next validation if saving fails.
	if err := saveWireGuardStateLocked(ctx, peers); err != nil {
		return err
	}
	viper.Set(flyctl.ConfigWireGuardState, peers)

	return nil
}
