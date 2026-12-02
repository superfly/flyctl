package server

import (
	"context"
	"errors"
	"io"
	"log"
	"testing"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
)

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
