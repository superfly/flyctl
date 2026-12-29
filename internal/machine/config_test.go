package machine

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func TestCloneConfig(t *testing.T) {
	assert.Nil(t, CloneConfig(nil))

	orig := &fly.MachineConfig{
		Image: "img",
		Env:   map[string]string{"A": "1"},
		Guest: &fly.MachineGuest{CPUs: 1},
		Services: []fly.MachineService{{
			Ports: []fly.MachinePort{{Port: new(80)}},
		}},
	}
	clone := CloneConfig(orig)
	require.Equal(t, orig, clone)

	// Mutating the clone must not reach the original.
	clone.Env["A"] = "2"
	clone.Guest.CPUs = 8
	*clone.Services[0].Ports[0].Port = 443
	assert.Equal(t, "1", orig.Env["A"])
	assert.Equal(t, 1, orig.Guest.CPUs)
	assert.Equal(t, 80, *orig.Services[0].Ports[0].Port)
}

func configTestContext(t *testing.T) (context.Context, *iostreams.IOStreams) {
	ios, _, _, _ := iostreams.Test()
	return iostreams.NewContext(t.Context(), ios), ios
}

func TestConfigCompare(t *testing.T) {
	ctx, _ := configTestContext(t)

	diff, err := configCompare(ctx, fly.MachineConfig{Image: "a"}, fly.MachineConfig{Image: "a"})
	require.NoError(t, err)
	assert.Empty(t, diff, "identical configs have no diff")

	diff, err = configCompare(ctx,
		fly.MachineConfig{Image: "registry/app:old", Env: map[string]string{"KEEP": "x"}},
		fly.MachineConfig{Image: "registry/app:new", Env: map[string]string{"KEEP": "x"}})
	require.NoError(t, err)
	// cmp.Diff randomly pads its output with non-breaking spaces, so match the line
	// marker and the content separately.
	assert.Regexp(t, `(?m)^-[\s\x{00a0}]+"image": "registry/app:old"$`, diff)
	assert.Regexp(t, `(?m)^\+[\s\x{00a0}]+"image": "registry/app:new"$`, diff)
	assert.NotContains(t, diff, `"KEEP"`, "unchanged fields are elided")
	assert.NotContains(t, diff, `"""`, "the cmp string delimiters are trimmed")
}

func TestConfirmConfigChanges(t *testing.T) {
	m := &fly.Machine{ID: "m1", Name: "web", Config: &fly.MachineConfig{Image: "old"}}

	t.Run("no changes", func(t *testing.T) {
		ctx, _ := configTestContext(t)
		ok, err := ConfirmConfigChanges(ctx, m, fly.MachineConfig{Image: "old"}, "")
		assert.False(t, ok)
		var noChanges *ErrNoConfigChangesFound
		assert.True(t, errors.As(err, &noChanges))
	})

	t.Run("non-interactive asks for --yes and still shows the diff", func(t *testing.T) {
		ctx, ios := configTestContext(t)
		ok, err := ConfirmConfigChanges(ctx, m, fly.MachineConfig{Image: "new"}, "")
		assert.False(t, ok)
		assert.True(t, prompt.IsNonInteractive(err), "got %v", err)
		assert.ErrorContains(t, err, "--yes")

		out := ios.Out.(interface{ String() string }).String()
		assert.Contains(t, out, "Configuration changes to be applied to machine: m1 (web)")
		assert.Contains(t, out, `"image": "new"`)
	})

	t.Run("custom prompt replaces the header", func(t *testing.T) {
		ctx, ios := configTestContext(t)
		_, _ = ConfirmConfigChanges(ctx, m, fly.MachineConfig{Image: "new"}, "Custom header\n")
		out := ios.Out.(interface{ String() string }).String()
		assert.Contains(t, out, "Custom header")
		assert.NotContains(t, out, "Configuration changes to be applied")
	})
}
