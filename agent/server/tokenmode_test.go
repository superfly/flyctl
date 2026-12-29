package server

import (
	"context"
	"errors"
	"io"
	"log"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
	"github.com/superfly/macaroon/resset"
)

func TestTokenModeForSSH(t *testing.T) {
	// As in tokens create ssh, restrict two copies of one app deploy token.
	deploy, err := macaroon.New([]byte("test"), flyio.LocationPermission, macaroon.NewSigningKey())
	require.NoError(t, err)
	require.NoError(t, deploy.Add(&flyio.Organization{ID: 42, Mask: resset.ActionAll}, &resset.IfPresent{
		Ifs: macaroon.NewCaveatSet(
			&flyio.Apps{Apps: resset.ResourceSet[uint64, resset.Action]{7: resset.ActionAll}},
			&flyio.FeatureSet{Features: resset.ResourceSet[string, resset.Action]{flyio.FeatureWireGuard: resset.ActionAll}},
		),
		Else: resset.ActionRead,
	}))
	restrict := func(caveats ...macaroon.Caveat) string {
		t.Helper()
		m, err := deploy.Clone()
		require.NoError(t, err)
		require.NoError(t, m.Add(caveats...))
		token, err := m.String()
		require.NoError(t, err)

		return token
	}
	readOnly := new(resset.ActionRead)
	mutations := &flyio.Mutations{Mutations: []string{"issueCertificate", "addWireGuardPeer"}}
	read := restrict(readOnly)
	ssh := read + "," + restrict(mutations)
	s := &server{
		Options:       Options{Logger: log.New(io.Discard, "", 0)},
		tokenModeFlag: func(context.Context, int) (bool, error) { return true, nil },
	}
	org := &fly.Organization{InternalNumericID: "42"}
	require.False(t, s.tokenModeFor(t.Context(), org, tokens.Parse(ssh)))
	require.True(t, s.tokenModeFor(t.Context(), &fly.Organization{InternalNumericID: "43"}, tokens.Parse(ssh)))

	for _, tc := range []struct {
		name, session string
	}{
		{"ssh and login", ssh + ",fo1_user"},
		{"ssh and deploy", ssh + "," + restrict()},
		{"malformed extra token", ssh + ",fm2_bad"},
		{"deploy and read", read + "," + restrict()},
		{"different mutations", read + "," + restrict(&flyio.Mutations{Mutations: []string{"addWireGuardPeer"}})},
		{"further restricted", read + "," + restrict(mutations, readOnly)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, s.tokenModeFor(t.Context(), org, tokens.Parse(tc.session)))
		})
	}

	// A discharge for the same token doesn't make this a mixed session.
	key := macaroon.NewEncryptionKey()
	require.NoError(t, deploy.Add3P(key, flyio.LocationAuthentication))
	ticket, err := deploy.ThirdPartyTicket(flyio.LocationAuthentication)
	require.NoError(t, err)
	_, discharge, err := macaroon.DischargeTicket(key, flyio.LocationAuthentication, ticket)
	require.NoError(t, err)
	auth, err := discharge.String()
	require.NoError(t, err)
	s.TokenMode = true
	require.True(t, s.tokenModeFor(t.Context(), org, tokens.Parse(ssh+","+auth)))
	withDischarge := restrict(readOnly) + "," + restrict(mutations) + "," + auth
	require.False(t, s.tokenModeFor(t.Context(), org, tokens.Parse(withDischarge)))
}

func TestTokenModeFor(t *testing.T) {
	org := func(id string) *fly.Organization {
		return &fly.Organization{InternalNumericID: id}
	}
	flag := func(on bool, err error) func(context.Context, int) (bool, error) {
		return func(context.Context, int) (bool, error) { return on, err }
	}

	cases := map[string]struct {
		local  bool
		legacy bool
		org    *fly.Organization
		flag   func(context.Context, int) (bool, error)
		want   bool
	}{
		"flag on, local off": {
			org: org("42"), flag: flag(true, nil),
			want: true,
		},
		"flag on, local on": {
			local: true, org: org("42"), flag: flag(true, nil),
			want: true,
		},
		"flag on, legacy token, local off": {
			legacy: true, org: org("42"), flag: flag(true, nil),
			want: false,
		},
		"flag on, legacy token, local on": {
			local: true, legacy: true, org: org("42"), flag: flag(true, nil),
			want: false,
		},
		"flag off, legacy token, local on": {
			local: true, legacy: true, org: org("42"), flag: flag(false, nil),
			want: false,
		},
		"flag off, local off": {
			org: org("42"), flag: flag(false, nil),
			want: false,
		},
		"flag off, local on": {
			local: true, org: org("42"), flag: flag(false, nil),
			want: true,
		},
		"org missing": {
			org: org(""), flag: flag(true, nil),
			want: false,
		},
		"org id zero": {
			org: org("0"), flag: flag(true, nil),
			want: false,
		},
		"org id not a number": {
			org: org("nope"), flag: flag(true, nil),
			want: false,
		},
		"flag evaluation fails, local off": {
			org: org("42"), flag: flag(true, errors.New("launchdarkly down")),
			want: false,
		},
		"flag evaluation fails, local on": {
			local: true, org: org("42"), flag: flag(false, errors.New("launchdarkly down")),
			want: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := &server{
				Options:       Options{Logger: log.New(io.Discard, "", 0), TokenMode: tc.local},
				tokenModeFlag: tc.flag,
			}

			toks := tokens.Parse("fm2_session")
			if tc.legacy {
				toks = tokens.Parse("fo1_session")
			}

			if got := s.tokenModeFor(context.Background(), tc.org, toks); got != tc.want {
				t.Errorf("tokenModeFor() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestTokenModeForPassesOrgID(t *testing.T) {
	var got int
	s := &server{
		Options: Options{Logger: log.New(io.Discard, "", 0)},
		tokenModeFlag: func(_ context.Context, orgID int) (bool, error) {
			got = orgID

			return false, nil
		},
	}

	s.tokenModeFor(context.Background(), &fly.Organization{InternalNumericID: "1234"}, tokens.Parse("fm2_session"))

	if got != 1234 {
		t.Errorf("flag evaluated for org %d, want 1234", got)
	}
}
