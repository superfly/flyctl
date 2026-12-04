package orgs

import (
	"context"
	"fmt"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
)

func flagContext(withOrgFlag bool) context.Context {
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	if withOrgFlag {
		fs.String("org", "", "")
	}

	return flag.NewContext(context.Background(), fs)
}

func TestOrgRequiredError(t *testing.T) {
	orgs := []uiex.Organization{{Slug: "personal"}, {Slug: "acme"}}

	err := orgRequiredError(flagContext(true), orgs, "")
	require.True(t, prompt.IsNonInteractive(err), "still a non-interactive error for callers that check")
	require.Equal(t, "an organization is required when not running interactively: pass its slug with --org or set FLY_ORG (yours: personal, acme)", err.Error())

	err = orgRequiredError(flagContext(false), orgs, "")
	require.Contains(t, err.Error(), "pass its slug as an argument (yours: personal, acme)")
	require.NotContains(t, err.Error(), "--org", "only name --org on commands that have it")

	err = orgRequiredError(flagContext(true), nil, "")
	require.Equal(t, "an organization is required when not running interactively: pass its slug with --org or set FLY_ORG", err.Error())

	var many []uiex.Organization
	for i := range maxOrgsInHint + 3 {
		many = append(many, uiex.Organization{Slug: fmt.Sprintf("org-%d", i)})
	}
	err = orgRequiredError(flagContext(true), many, "")
	require.Contains(t, err.Error(), "org-9, and 3 more; see `fly orgs list`)")
	require.NotContains(t, err.Error(), "org-10")
}
