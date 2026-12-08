package launch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/iostreams"
)

func TestDetermineSourceInfoDockerfileDetection(t *testing.T) {
	t.Setenv("OPT_OUT_GITHUB_ACTIONS", "1")

	tests := []struct {
		name               string
		files              map[string]string
		expectedDockerfile string
		expectedBuildPath  string
	}{
		{
			name: "Containerfile",
			files: map[string]string{
				"Containerfile": "FROM alpine\nEXPOSE 3000\n",
			},
			expectedDockerfile: "Containerfile",
			expectedBuildPath:  "Containerfile",
		},
		{
			name: "Dockerfile takes precedence",
			files: map[string]string{
				"Containerfile": "FROM alpine\nEXPOSE 3000\n",
				"Dockerfile":    "FROM alpine\nEXPOSE 8080\n",
			},
			expectedDockerfile: "Dockerfile",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, tt.files)

			io, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), io)
			ctx = flagctx.NewContext(ctx, pflag.NewFlagSet("test", pflag.ContinueOnError))

			sourceInfo, build, err := determineSourceInfo(ctx, appconfig.NewConfig(), false, dir)
			require.NoError(t, err)
			require.NotNil(t, sourceInfo)
			require.NotNil(t, build)
			require.Equal(t, filepath.Join(dir, tt.expectedDockerfile), sourceInfo.DockerfilePath)
			require.Equal(t, tt.expectedBuildPath, build.Dockerfile)
		})
	}
}

// unsetCIEnv hides the CI the tests may be running in, so launch behaves as
// it would for someone at a machine without a terminal.
func unsetCIEnv(t *testing.T) {
	t.Helper()

	// env.IsCI only checks presence, so unset rather than blank them.
	for _, k := range []string{"CI", "GITHUB_ACTIONS", "CONTINUOUS_INTEGRATION", "BUILD_NUMBER", "RUN_ID"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

// newSourceInfoCtx carries every launch flag, with or without a terminal.
func newSourceInfoCtx(t *testing.T, terminal bool, args ...string) context.Context {
	t.Helper()

	unsetCIEnv(t)

	ios, _, _, _ := iostreams.Test()
	ios.SetStdinTTY(terminal)
	ios.SetStdoutTTY(terminal)
	ctx := iostreams.NewContext(context.Background(), ios)

	flags := New().Flags()
	require.NoError(t, flags.Parse(args))

	return flagctx.NewContext(ctx, flags)
}

// A blank app is never deployed. In a terminal someone reads "Continuing with
// a blank app"; headless, the empty app and exit 0 pass for a successful
// launch, so fail before anything is created unless --no-deploy asks for it.
func TestDetermineSourceInfoNothingToBuild(t *testing.T) {
	t.Run("headless fails with directions", func(t *testing.T) {
		_, _, err := determineSourceInfo(newSourceInfoCtx(t, false), appconfig.NewConfig(), false, t.TempDir())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "Dockerfile")
		assert.Contains(t, err.Error(), "--no-deploy")
	})

	t.Run("headless --no-deploy continues with a blank app", func(t *testing.T) {
		srcInfo, _, err := determineSourceInfo(newSourceInfoCtx(t, false, "--no-deploy"), appconfig.NewConfig(), false, t.TempDir())

		require.NoError(t, err)
		assert.Nil(t, srcInfo)
	})

	t.Run("headless --no-deploy --now still fails", func(t *testing.T) {
		// --now overrides --no-deploy, so this asks for a deploy.
		_, _, err := determineSourceInfo(newSourceInfoCtx(t, false, "--no-deploy", "--now"), appconfig.NewConfig(), false, t.TempDir())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "drop --now")
	})

	t.Run("headless --manifest only prints the plan", func(t *testing.T) {
		// `fly launch --manifest > plan.json` creates and deploys nothing, so
		// there's no false success to prevent.
		srcInfo, _, err := determineSourceInfo(newSourceInfoCtx(t, false, "--manifest"), appconfig.NewConfig(), false, t.TempDir())

		require.NoError(t, err)
		assert.Nil(t, srcInfo)
	})

	t.Run("headless --no-create-app only writes fly.toml", func(t *testing.T) {
		srcInfo, _, err := determineSourceInfo(newSourceInfoCtx(t, false, "--no-create-app"), appconfig.NewConfig(), false, t.TempDir())

		require.NoError(t, err)
		assert.Nil(t, srcInfo)
	})

	t.Run("terminal continues with a blank app", func(t *testing.T) {
		srcInfo, _, err := determineSourceInfo(newSourceInfoCtx(t, true), appconfig.NewConfig(), false, t.TempDir())

		require.NoError(t, err)
		assert.Nil(t, srcInfo)
	})

	t.Run("CI with a terminal fails like headless", func(t *testing.T) {
		ctx := newSourceInfoCtx(t, true)
		t.Setenv("CI", "true")

		_, _, err := determineSourceInfo(ctx, appconfig.NewConfig(), false, t.TempDir())

		require.Error(t, err)
	})

	t.Run("plan propose keeps its own error", func(t *testing.T) {
		// The deployer runs propose headless; it has no --no-deploy to suggest.
		ctx := context.WithValue(newSourceInfoCtx(t, false), plan.PlanStepKey, "propose")

		_, _, err := determineSourceInfo(ctx, appconfig.NewConfig(), false, t.TempDir())

		require.Error(t, err)
		assert.NotContains(t, err.Error(), "--no-deploy")
	})
}

// Launch reads --no-create-app in several places; its --no-create alias and
// plan propose's own --no-create flag must count too.
func TestNoCreateApp(t *testing.T) {
	for _, args := range [][]string{{"--no-create-app"}, {"--no-create"}} {
		assert.True(t, noCreateApp(newSourceInfoCtx(t, false, args...)), args)
	}
	assert.False(t, noCreateApp(newSourceInfoCtx(t, false)))
	// The canonical flag wins, as in ApplyAliases.
	assert.False(t, noCreateApp(newSourceInfoCtx(t, false, "--no-create", "--no-create-app=false")))
}

func TestLaunchCopiedBuildOverrides(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"Dockerfile.new": "FROM alpine AS runtime\n",
	})
	dockerfile := filepath.Join(dir, "Dockerfile.new")
	level := 3
	compose := &appconfig.BuildCompose{File: "compose.yml"}
	existing := &appconfig.Build{
		Builder:           "paketobuildpacks/builder",
		Args:              map[string]string{"MODE": "production"},
		Buildpacks:        []string{"paketo-buildpacks/go"},
		Image:             "example/old-image",
		Settings:          map[string]any{"foo": "bar"},
		Builtin:           "node",
		Dockerfile:        "Dockerfile.old",
		Ignorefile:        ".customignore",
		DockerBuildTarget: "runtime",
		Compose:           compose,
		Compression:       "gzip",
		CompressionLevel:  &level,
	}

	t.Run("dockerfile replaces competing strategies", func(t *testing.T) {
		cfg := appconfig.NewConfig()
		cfg.Build = existing
		ctx := newSourceInfoCtx(t, false, "--dockerfile", dockerfile)

		_, build, err := determineSourceInfo(ctx, cfg, true, dir)
		require.NoError(t, err)
		require.Equal(t, &appconfig.Build{
			Args:              existing.Args,
			Dockerfile:        dockerfile,
			Ignorefile:        existing.Ignorefile,
			DockerBuildTarget: existing.DockerBuildTarget,
			Compose:           compose,
			Compression:       existing.Compression,
			CompressionLevel:  existing.CompressionLevel,
		}, build)
	})

	t.Run("dockerfile flags override copied options", func(t *testing.T) {
		cfg := appconfig.NewConfig()
		cfg.Build = existing
		ctx := newSourceInfoCtx(t, false,
			"--dockerfile", dockerfile,
			"--ignorefile", ".newignore",
			"--build-target", "new-target",
		)

		_, build, err := determineSourceInfo(ctx, cfg, true, dir)
		require.NoError(t, err)
		assert.Empty(t, build.Ignorefile)
		assert.Empty(t, build.DockerBuildTarget)
		assert.Equal(t, existing.Args, build.Args)
		assert.Equal(t, compose, build.Compose)
	})

	t.Run("image replaces the build configuration", func(t *testing.T) {
		cfg := appconfig.NewConfig()
		cfg.Build = existing
		ctx := newSourceInfoCtx(t, false, "--dockerfile", dockerfile, "--image", "example/new-image")

		_, build, err := determineSourceInfo(ctx, cfg, true, dir)
		require.NoError(t, err)
		require.Equal(t, &appconfig.Build{Image: "example/new-image"}, build)
	})
}
