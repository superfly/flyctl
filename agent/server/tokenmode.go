package server

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/macaroon/bundle"
	"github.com/superfly/macaroon/flyio"
	"github.com/superfly/macaroon/resset"
)

// tokenModeFlagTimeout bounds the flag fetch that precedes building a
// tunnel, so an unreachable LaunchDarkly delays the tunnel by at most this
// much before the local config decides.
const tokenModeFlagTimeout = 5 * time.Second

// tokenModeFor decides whether the tunnel about to be built should go
// through the token gateway: yes when the wireguard-token-mode feature flag
// is on for the organization the tunnel is for, otherwise whatever the local
// config said when the agent started (s.TokenMode).
//
// The flag is evaluated afresh on every call so a rollout reaches agents
// that have been running for days. The organization is the rollout unit, so
// an org token never has to resolve to a user. The context is the one the
// rest of flyctl sends (see launchdarkly.NewClient): its org key is shared,
// so a percentage rollout must bucket by the organization's id attribute to
// move org by org. Whenever the org has no numeric id, or LaunchDarkly is
// unreachable, the local config decides, as if the flag were off.
//
// Legacy sessions and sessions using only the org's SSH token need
// API-registered peers even when token mode is enabled.
func (s *server) tokenModeFor(ctx context.Context, org *fly.Organization, sessionToks *tokens.Tokens) bool {
	session := s.tokensFor(sessionToks).Copy()
	macs := session.GetMacaroonTokens()
	if len(macs) == 0 {
		s.print("session has no macaroons; not using token mode")

		return false
	}

	orgID, err := orgNumericID(org)
	if err != nil {
		s.printf("%s flag: %v; using local config (token mode %t)", launchdarkly.WireGuardTokenModeFlag, err, s.TokenMode)

		return s.TokenMode
	}

	if len(session.GetUserTokens()) == 0 && isSSHOnly(macs, orgID) {
		s.print("using an API-registered WireGuard peer for an SSH token")

		return false
	}

	ctx, cancel := context.WithTimeoutCause(ctx, tokenModeFlagTimeout, fmt.Errorf("evaluating %s flag: %w", launchdarkly.WireGuardTokenModeFlag, context.DeadlineExceeded))
	defer cancel()

	evaluate := s.tokenModeFlag
	if evaluate == nil {
		evaluate = s.evaluateTokenModeFlag
	}

	on, err := evaluate(ctx, orgID)
	if err != nil {
		s.printf("%s flag: %v; using local config (token mode %t)", launchdarkly.WireGuardTokenModeFlag, err, s.TokenMode)

		return s.TokenMode
	}

	if on {
		s.print("token mode enabled by feature flag")

		return true
	}

	return s.TokenMode
}

// "fly tokens create ssh" makes two copies of one app token. One allows reads,
// the other allows addWireGuardPeer via GraphQL but not a gateway write.
// This is only a routing hint. The API authorizes registration as usual.
func isSSHOnly(macs []string, orgID int) bool {
	if len(macs) < 2 {
		return false
	}
	b, err := flyio.ParseBundle(strings.Join(macs, ","))
	if err != nil || b.Len() != len(macs) { // ParseBundle drops unrelated discharges.
		return false
	}
	perms := bundle.Map(b.Select(flyio.IsPermissionToken), bundle.Macaroon.UnsafeMacaroon)
	if len(perms) != 2 || perms[0].Nonce.UUID() != perms[1].Nonce.UUID() {
		return false
	}
	// The two copies differ only in the final caveat appended by runSSH.
	read, write := perms[0].UnsafeCaveats.Caveats, perms[1].UnsafeCaveats.Caveats
	last := len(read) - 1
	if last < 0 || len(read) != len(write) {
		return false
	}
	action, ok := read[last].(*resset.Action)
	if !ok || *action != resset.ActionRead {
		return false
	}
	mutations, ok := write[last].(*flyio.Mutations)
	if !ok || !slices.Equal(mutations.Mutations, []string{"issueCertificate", "addWireGuardPeer"}) {
		return false
	}
	scope := &perms[0].UnsafeCaveats
	org, err := flyio.OrganizationScope(scope)

	return err == nil && org == uint64(orgID) && len(flyio.AppScope(scope)) == 1 &&
		reflect.DeepEqual(read[:last], write[:last])
}

// orgNumericID is the number LaunchDarkly rollouts bucket by. Zero is not an
// organization: every context with id 0 would share one bucket.
func orgNumericID(org *fly.Organization) (int, error) {
	if org == nil || org.InternalNumericID == "" {
		return 0, fmt.Errorf("organization has no numeric id")
	}

	id, err := strconv.Atoi(org.InternalNumericID)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("invalid organization numeric id %q", org.InternalNumericID)
	}

	return id, nil
}

// flagClients holds one feature-flag client per organization id, so that
// repeated establishes for the same org refresh a client instead of building
// one.
type flagClients struct {
	mu    sync.Mutex
	byOrg map[int]*launchdarkly.Client
}

func (fc *flagClients) get(orgID int) *launchdarkly.Client {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	if c := fc.byOrg[orgID]; c != nil {
		return c
	}

	if fc.byOrg == nil {
		fc.byOrg = make(map[int]*launchdarkly.Client)
	}

	c := launchdarkly.NewOrgClient(orgID)
	fc.byOrg[orgID] = c

	return c
}

// evaluateTokenModeFlag is the default tokenModeFlag: it asks LaunchDarkly
// for the organization's current flags and reports wireguard-token-mode.
func (s *server) evaluateTokenModeFlag(ctx context.Context, orgID int) (bool, error) {
	c := s.flagClients.get(orgID)

	if err := c.Refresh(ctx); err != nil {
		return false, err
	}

	return c.WireGuardTokenModeEnabled(), nil
}
