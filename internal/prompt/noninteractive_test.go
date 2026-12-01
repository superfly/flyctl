package prompt

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

func nonInteractiveContext(t *testing.T) context.Context {
	t.Helper()

	ios, _, _, _ := iostreams.Test()

	return iostreams.NewContext(t.Context(), ios)
}

// A prompt that can't run used to fail with only "prompt: non interactive",
// which doesn't say what was being asked. It now quotes the question, and
// still matches ErrNonInteractive for callers that fall back to a default.
func TestPromptsQuoteTheQuestionWhenNonInteractive(t *testing.T) {
	ctx := nonInteractiveContext(t)
	var (
		s   string
		i   int
		idx []int
	)

	for name, ask := range map[string]func() error{
		"Confirm":     func() error { _, err := Confirm(ctx, "Delete it?"); return err },
		"ConfirmYes":  func() error { _, err := ConfirmYes(ctx, "Delete it?"); return err },
		"Select":      func() error { return Select(ctx, &i, "Delete it?", "", "a", "b") },
		"MultiSelect": func() error { return MultiSelect(ctx, &idx, "Delete it?", nil, "a", "b") },
		"String":      func() error { return String(ctx, &s, "Delete it?", "", false) },
		"Password":    func() error { return Password(ctx, &s, "Delete it?", false) },
		"Int":         func() error { return Int(ctx, &i, "Delete it?", 0, false) },
	} {
		t.Run(name, func(t *testing.T) {
			err := ask()
			require.ErrorIs(t, err, ErrNonInteractive)
			assert.True(t, IsNonInteractive(err))
			assert.Equal(t, `can't ask "Delete it?" when not running interactively; check --help for a flag or argument that answers it`, err.Error())
		})
	}
}

func TestPromptQuoteDropsColor(t *testing.T) {
	_, err := Confirm(nonInteractiveContext(t), "\x1b[33mContinue?\x1b[0m")

	assert.EqualError(t, err, `can't ask "Continue?" when not running interactively; check --help for a flag or argument that answers it`)
}

// The errors that stand in for an org, region or name prompt name a flag only
// when the running command registers it.
func TestRequiredErrorsNameOnlyRegisteredFlags(t *testing.T) {
	withFlags := func(names ...string) context.Context {
		flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
		for _, n := range names {
			flags.String(n, "", "")
		}

		return flag.NewContext(t.Context(), flags)
	}

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"org with --org", orgRequired(withFlags("org")), "an organization must be specified when not running interactively: pass --org <slug> or set FLY_ORG (fly orgs list shows slugs)"},
		{"org without --org", orgRequired(withFlags()), "an organization must be specified when not running interactively: set FLY_ORG to its slug (fly orgs list shows slugs)"},
		{"org without flags in context", orgRequired(t.Context()), "an organization must be specified when not running interactively: set FLY_ORG to its slug (fly orgs list shows slugs)"},
		{"region with --region", regionRequired(withFlags("region")), "a region must be specified when not running interactively: pass --region <code> (fly platform regions shows codes)"},
		{"regions with their flag", regionsRequired(withFlags("replica-regions"), "replica-regions"), "regions must be specified when not running interactively: pass --replica-regions with a comma-separated list of region codes (fly platform regions shows codes)"},
		{"name with both flags", nameRequired(withFlags("name", "generate-name")), "a name must be specified when not running interactively: pass --name <name>, or pass --generate-name to have one made up"},
		{"name with --generate-name only", nameRequired(withFlags("generate-name")), "a name must be specified when not running interactively: pass --generate-name to have one made up"},
		{"name with --name", nameRequired(withFlags("name")), "a name must be specified when not running interactively: pass --name <name>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.EqualError(t, tc.err, tc.want)
			assert.True(t, IsNonInteractive(tc.err))
		})
	}
}

func TestPromptQuoteKeepsFirstLine(t *testing.T) {
	_, err := Confirm(nonInteractiveContext(t), "Dedicated IPv4 addresses cost $2/mo.\nAre you ok with this?")

	assert.EqualError(t, err, `can't ask "Dedicated IPv4 addresses cost $2/mo. ..." when not running interactively; check --help for a flag or argument that answers it`)
}

// The quoted question keeps its own quotes and backslashes as they are, so a
// Windows path reads the way it was written.
func TestPromptQuoteDoesNotEscape(t *testing.T) {
	_, err := ConfirmOverwrite(nonInteractiveContext(t), `C:\app\fly.toml`)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `can't ask "Overwrite "C:\app\fly.toml"?"`)
	assert.True(t, IsNonInteractive(err))
}
