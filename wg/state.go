package wg

import (
	"fmt"
	"net"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/terminal"
	"golang.zx2c4.com/wireguard/device"
)

type WireGuardState struct {
	Org          string                   `json:"org"`
	Name         string                   `json:"name"`
	Region       string                   `json:"region"`
	LocalPublic  string                   `json:"localpublic"`
	LocalPrivate string                   `json:"localprivate"`
	DNS          string                   `json:"dns"`
	Peer         fly.CreatedWireGuardPeer `json:"peer"`
	// PresharedKey is the peer's WireGuard preshared key, base64: web's for
	// a registered peer, the gateway's for a token-mode one. It's empty for
	// a peer without one: peers saved by older flyctl versions, and
	// token-mode peers of a gateway that doesn't give them.
	PresharedKey string `json:"presharedkey,omitempty"`
}

type States map[string]*WireGuardState

// BUG(tqbf): Obviously all this needs to go, and I should just
// make my code conform to the marshal/unmarshal protocol wireguard-go
// uses, but in the service of landing this feature, I'm just going
// to apply a layer of spackle for now.
func (s *WireGuardState) TunnelConfig() *Config {
	skey := PrivateKey{}
	if err := skey.UnmarshalText([]byte(s.LocalPrivate)); err != nil {
		panic(fmt.Sprintf("martian local private key: %s", err))
	}

	pkey := PublicKey{}
	if err := pkey.UnmarshalText([]byte(s.Peer.Pubkey)); err != nil {
		panic(fmt.Sprintf("martian local public key: %s", err))
	}

	_, lnet, err := net.ParseCIDR(fmt.Sprintf("%s/120", s.Peer.Peerip))
	if err != nil {
		panic(fmt.Sprintf("martian local public: %s/120: %s", s.Peer.Peerip, err))
	}

	raddr := net.ParseIP(s.Peer.Peerip).To16()
	for i := 6; i < 16; i++ {
		raddr[i] = 0
	}

	// BUG(tqbf): for now, we never manage tunnels for different
	// organizations, and while this comment is eating more space
	// than the code I'd need to do this right, it's more fun to
	// type, so we just hardcode.
	_, rnet, _ := net.ParseCIDR(fmt.Sprintf("%s/48", raddr))

	raddr[15] = 3
	dns := net.ParseIP(raddr.String())

	// BUG(tqbf): I think this dance just because these needed to
	// parse for Ben's TOML code.
	wgl := IPNet(*lnet)
	wgr := IPNet(*rnet)

	var wgLogLevel int
	switch terminal.GetLogLevel() {
	case logger.Debug:
		wgLogLevel = device.LogLevelVerbose
	case logger.Info | logger.Warn | logger.Error:
		wgLogLevel = device.LogLevelError
	}

	var psk *PresharedKey
	if s.PresharedKey != "" {
		psk = &PresharedKey{}
		if err := psk.UnmarshalText([]byte(s.PresharedKey)); err != nil {
			panic(fmt.Sprintf("martian preshared key: %s", err))
		}
	}

	return &Config{
		LocalPrivateKey: skey,
		LocalNetwork:    &wgl,
		PresharedKey:    psk,
		RemotePublicKey: pkey,
		RemoteNetwork:   &wgr,
		Endpoint:        net.JoinHostPort(s.Peer.Endpointip, "51820"),
		DNS:             dns,
		LogLevel:        wgLogLevel,
	}
}
