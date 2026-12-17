package deploy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func composeProject(t *testing.T, services string) (context.Context, *appconfig.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Mkdir("nested", 0o700))
	require.NoError(t, os.WriteFile("fly.toml", []byte("app='sample'\n[build.compose]\nfile='nested/compose.yml'\n"), 0o600))
	require.NoError(t, os.WriteFile("nested/compose.yml", []byte("services:\n"+services+"\n"), 0o600))
	cfg, err := appconfig.LoadConfig("fly.toml")
	require.NoError(t, err)
	cmd := New()
	require.NoError(t, cmd.ParseFlags(nil))
	ctx := state.WithWorkingDirectory(flag.NewContext(t.Context(), cmd.Flags()), dir)
	ctx = launchdarkly.NewContextWithClient(ctx, &launchdarkly.Client{})
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
		t.Fatal("unexpected builder setup")
		return nil, nil
	}})

	return ctx, cfg
}

func TestComposeImageOnly(t *testing.T) {
	ctx, cfg := composeProject(t, "  cache: {image: 'redis:7'}\n  app: {image: 'example/web:1'}")
	for _, stray := range []bool{false, true} {
		if stray {
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM unrelated"), 0o600))
		}
		img, err := prepareDeploymentImage(ctx, &flaps.App{Name: "sample"}, cfg)
		require.NoError(t, err)
		require.Equal(t, "example/web:1", img.Tag)
		md, err := stabMachineDeployment(cfg)
		require.NoError(t, err)
		md.img = img.Tag
		input, err := md.launchInputForLaunch("app", nil)
		require.NoError(t, err)
		images := map[string]string{}
		for _, c := range input.Config.Containers {
			images[c.Name] = c.Image
		}
		require.Equal(t, map[string]string{"app": "example/web:1", "cache": "redis:7"}, images)
	}
}

func TestComposeReleaseCommand(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {image: 'example/web:1'}")
	cfg.Deploy = &appconfig.Deploy{ReleaseCommand: "migrate"}
	img, err := prepareDeploymentImage(ctx, &flaps.App{}, cfg)
	require.NoError(t, err)
	md, err := stabMachineDeployment(cfg)
	require.NoError(t, err)
	md.img = img.Tag
	release, err := md.launchInputForReleaseCommand(nil)
	require.NoError(t, err)
	require.Equal(t, "example/web:1", release.Config.Image)

	require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM migrations"), 0o600))
	source, err := selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Zero(t, source, "keep building the existing release image")
	require.NoError(t, flag.FromContext(ctx).Set("skip-release-command", "true"))
	source, err = selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "example/web:1", source.image)
}

func TestComposeCommandImages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
	}{
		{"console", "console_command = '/console'"},
		{"app check", "[[machine_checks]]\ncommand = ['/check']"},
		{"http check", "[http_service]\ninternal_port = 8080\n[[http_service.machine_checks]]\ncommand = ['/check']"},
		{"service check", "[[services]]\ninternal_port = 8080\n[[services.machine_checks]]\ncommand = ['/check']"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := composeProject(t, "  web: {image: 'nginx:latest'}\n  cache: {image: 'redis:7'}")
			data := "app='sample'\n" + tc.config + "\n[build.compose]\nfile='nested/compose.yml'\n"
			require.NoError(t, os.WriteFile("fly.toml", []byte(data), 0o600))
			cfg, err := appconfig.LoadConfig("fly.toml")
			require.NoError(t, err)
			require.NoError(t, flag.FromContext(ctx).Set("skip-release-command", "true"))
			_, err = selectComposeSource(ctx, cfg)
			require.ErrorContains(t, err, "--image")
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
			source, err := selectComposeSource(ctx, cfg)
			require.NoError(t, err)
			require.Zero(t, source, "retain the project Dockerfile for configured commands")
		})
	}
	ctx, cfg := composeProject(t, "  app: {image: 'web:1'}")
	cfg.MachineChecks = []*appconfig.ServiceMachineCheck{{Image: "tools:1", Command: []string{"/check"}}}
	require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM unrelated"), 0o600))
	source, err := selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "web:1", source.image)
	cfg.MachineChecks[0].Image = ""
	source, err = selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Zero(t, source)
}

func TestComposeAdHocConsoleImage(t *testing.T) {
	const repo = "registry.fly.io/sample"
	const digest = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const tools = repo + ":tools" + digest
	for _, tc := range []struct {
		name, previous, service, next, state string
		keep                                 bool
	}{
		{"tools and service in one repository", tools, repo + ":web", repo + ":web-v2", fly.MachineStateStopped, true},
		{"separate tools image", tools, "web:1", "web:2", fly.MachineStateStopped, true},
		{"release with resolved digest", repo + ":web" + digest, repo + ":web", "web:2", fly.MachineStateStopped, false},
		{"same content under two tags", repo + ":tools" + digest, repo + ":web" + digest, "web:2", fly.MachineStateStopped, false},
		{"service tag changed", repo + ":web", repo + ":web", repo + ":web-v2", fly.MachineStateStopped, false},
		{"service registry changed", repo + ":web", repo + ":web", "web:2", fly.MachineStateStopped, false},
		{"first Compose deploy", repo + ":web", "", "web:2", fly.MachineStateStopped, false},
		{"removed tools and service", tools, repo + ":web", repo + ":web-v2", fly.MachineStateDestroyed, true},
		{"removed service changed registry", repo + ":web", repo + ":web", "web:2", fly.MachineStateDestroyed, false},
		{"no retained Machine", tools, "", "web:2", "", true},
		{"another app", "registry.fly.io/sample-2:tools", "web:1", "web:2", fly.MachineStateStopped, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  app: {image: '"+tc.next+"'}")
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
			ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{ListReleasesFunc: func(_ context.Context, app string, count int) ([]uiex.Release, error) {
				require.Equal(t, "sample", app)
				require.Equal(t, 1, count)
				return []uiex.Release{{ID: "latest", ImageRef: tc.previous}}, nil
			}})
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(_ context.Context, app, query string) ([]*fly.Machine, error) {
				require.Equal(t, "sample", app)
				require.Equal(t, "include_deleted=true&metadata.fly_release_id=latest", query)
				if tc.state == "" {
					return nil, nil
				}
				mc := &fly.MachineConfig{Image: tc.previous, Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
					fly.MachineConfigMetadataKeyFlyReleaseId:       "latest",
				}}
				if tc.service != "" {
					mc.Containers = []*fly.ContainerConfig{{Name: "app", Image: tc.service}}
				}
				check := &fly.MachineConfig{Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
					fly.MachineConfigMetadataKeyFlyReleaseId:       "latest",
					fly.MachineConfigMetadataKeyFlyProcessGroup:    fly.MachineProcessGroupFlyAppTestMachineCommand,
				}}

				return []*fly.Machine{{State: fly.MachineStateDestroyed, Config: check}, {State: tc.state, Config: mc}}, nil
			}})
			source, err := selectComposeSource(ctx, cfg)
			require.NoError(t, err)
			if tc.keep {
				require.Zero(t, source, "keep building the current project Dockerfile for fly console -C")
			} else {
				require.Equal(t, tc.next, source.image)
			}

			// A separate build must produce the same image as a regular deploy.
			require.NoError(t, flag.FromContext(ctx).Set("build-only", "true"))
			require.NoError(t, flag.FromContext(ctx).Set("image-label", "tools-v2"))
			for _, push := range []string{"false", "true"} {
				require.NoError(t, flag.FromContext(ctx).Set("push", push))
				split, err := selectComposeSource(ctx, cfg)
				require.NoError(t, err)
				require.Equal(t, source, split)
				if tc.keep {
					opts, err := validateImageInputs(ctx, cfg, split)
					require.NoError(t, err)
					require.Equal(t, push == "true", opts.Publish)
					require.Equal(t, "tools-v2", opts.ImageLabel)
				}
			}
		})
	}
}

func TestComposeConsoleLookup(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {image: 'web:2'}")
	lookups := 0
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
			lookups++
			return nil, context.DeadlineExceeded
		},
	})
	source, err := selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "web:2", source.image)
	require.NoError(t, flag.FromContext(ctx).Set("build-only", "true"))
	require.NoError(t, flag.FromContext(ctx).Set("push", "true"))
	_, err = prepareDeploymentImage(ctx, &flaps.App{}, cfg)
	require.ErrorContains(t, err, "--push")
	require.Zero(t, lookups)

	require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
	_, err = selectComposeSource(ctx, cfg)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 1, lookups)

	ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
		return []uiex.Release{{ID: "latest", ImageRef: "registry.fly.io/sample:tools"}}, nil
	}})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
		return nil, context.Canceled
	}})
	_, err = selectComposeSource(ctx, cfg)
	require.ErrorIs(t, err, context.Canceled)
}

func TestComposeReleaseImage(t *testing.T) {
	ctx, cfg := composeProject(t, "  web: {image: 'nginx:latest'}\n  cache: {image: 'redis:7'}")
	source, err := selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "redis:7", source.image)
	cfg.Deploy = &appconfig.Deploy{ReleaseCommand: "migrate"}
	_, err = selectComposeSource(ctx, cfg)
	require.ErrorContains(t, err, "--image")
	cfg.Build.Image = "example/release"
	source, err = selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Zero(t, source)
}

func TestComposeBuild(t *testing.T) {
	for _, tc := range []struct{ build, want string }{
		{"./api", "Dockerfile"},
		{"api", "dockerfile"},
		{"{context: api, dockerfile: custom}", "custom"},
	} {
		t.Run(tc.build, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  web: {build: "+tc.build+"}\n  cache: {image: 'redis:7'}")
			require.NoError(t, os.Mkdir("nested/api", 0o700))
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM unrelated"), 0o600))
			_, err := prepareDeploymentImage(ctx, &flaps.App{}, cfg)
			require.ErrorIs(t, err, os.ErrNotExist)
			path := filepath.Join("nested", "api", tc.want)
			require.NoError(t, os.WriteFile(path, []byte("FROM scratch"), 0o600))
			source, err := selectComposeSource(ctx, cfg)
			require.NoError(t, err)
			want, err := filepath.Abs(path)
			require.NoError(t, err)
			require.Equal(t, filepath.Dir(want), source.contextDir)
			info, err := os.Stat(source.dockerfile)
			require.NoError(t, err)
			expected, err := os.Stat(want)
			require.NoError(t, err)
			require.True(t, os.SameFile(expected, info))
			md, err := stabMachineDeployment(cfg)
			require.NoError(t, err)
			input, err := md.launchInputForLaunch("app", nil)
			require.NoError(t, err)
			require.Len(t, input.Config.Containers, 2)
			for _, c := range input.Config.Containers {
				require.Equal(t, map[string]string{"web": md.img, "cache": "redis:7"}[c.Name], c.Image)
			}
		})
	}
}

func TestComposeInvalidSource(t *testing.T) {
	for _, services := range []string{"  app: {}", "  app: {image: 'bad tag'}", "  app: {build: .}\n  web: {build: .}", "  app: {build: 123}", "  app: {build: {context: ../../}}"} {
		ctx, cfg := composeProject(t, services)
		_, err := selectComposeSource(ctx, cfg)
		require.Error(t, err, services)
	}
}

func TestComposeBuildProjectBoundary(t *testing.T) {
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "Dockerfile"), []byte("FROM outside"), 0o600))
	ctx, cfg := composeProject(t, "  app: {build: api}")
	if err := os.Symlink(outside, "nested/api"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := selectComposeSource(ctx, cfg)
	require.ErrorContains(t, err, "inside the project")
	cfg.MarkStoredRelease()
	_, err = selectComposeSource(ctx, cfg)
	require.ErrorContains(t, err, "stored release")
}

func TestComposeAutoDetection(t *testing.T) {
	ctx, _ := composeProject(t, "  app: {image: 'nested:1'}")
	require.NoError(t, os.WriteFile("nested/fly.toml", []byte("app='sample'\n[build.compose]\n"), 0o600))
	cfg, err := appconfig.LoadConfig("nested/fly.toml")
	require.NoError(t, err)
	img, err := prepareDeploymentImage(ctx, &flaps.App{}, cfg)
	require.NoError(t, err)
	require.Equal(t, "nested:1", img.Tag)

	// A different file appearing after image selection must not replace it.
	require.NoError(t, os.WriteFile("compose.yaml", []byte("services:\n  app: {image: 'root:1'}\n"), 0o600))
	require.NoError(t, os.Rename("nested/compose.yml", "nested/moved.yml"))
	_, err = cfg.ToMachineConfig("app", nil)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Fresh deployments still support projects with only a root Compose file.
	cfg, err = appconfig.LoadConfig("nested/fly.toml")
	require.NoError(t, err)
	img, err = prepareDeploymentImage(ctx, &flaps.App{}, cfg)
	require.NoError(t, err)
	require.Equal(t, "root:1", img.Tag)
}

func TestComposeConfigSelectionWithImage(t *testing.T) {
	ctx, _ := composeProject(t, "  app: {image: 'nested:1'}")
	require.NoError(t, os.WriteFile("compose.yaml", []byte("services:\n  app: {image: 'root:1'}\n"), 0o600))
	require.NoError(t, os.WriteFile("nested/fly.toml", []byte("app='sample'\n[build.compose]\n"), 0o600))
	cfg, err := appconfig.LoadConfig("nested/fly.toml")
	require.NoError(t, err)
	require.NoError(t, flag.FromContext(ctx).Set("image", "example/web:1"))
	ios, _, _, stderr := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	ctx = config.NewContext(ctx, &config.Config{})
	cfg, err = determineAppConfig(appconfig.WithConfig(ctx, cfg))
	require.NoError(t, err)
	require.Contains(t, stderr.String(), "Using Compose file compose.yaml")
	mc, err := cfg.ToMachineConfig("app", nil)
	require.NoError(t, err)
	require.Len(t, mc.Containers, 1)
	require.Equal(t, "root:1", mc.Containers[0].Image)
	require.NoError(t, os.Rename("compose.yaml", "moved.yaml"))
	_, err = cfg.ToMachineConfig("app", nil)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestComposeBuildOptions(t *testing.T) {
	for _, args := range []string{
		"{MODE: prod, COUNT: 3, FLAG: true, EMPTY: '', DATA: 'a=b', UNSET: null}",
		"['MODE=prod', 'COUNT=3', 'FLAG=true', 'EMPTY=', 'DATA=a=b', UNSET]",
	} {
		ctx, cfg := composeProject(t, "  app: {build: {context: api, dockerfile: custom, target: runtime, args: "+args+"}}")
		t.Setenv("UNSET", "local-only")
		require.NoError(t, os.Mkdir("nested/api", 0o700))
		require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM unrelated"), 0o600))
		path, err := filepath.Abs("nested/api/custom")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte("FROM scratch AS runtime"), 0o600))
		options := func() imgsrc.ImageOptions {
			t.Helper()
			source, err := selectComposeSource(ctx, cfg)
			require.NoError(t, err)
			opts, err := validateImageInputs(ctx, cfg, source)
			require.NoError(t, err)
			require.Equal(t, filepath.Dir(path), opts.WorkingDir)
			require.Equal(t, path, opts.DockerfilePath)

			return opts
		}
		opts := options()
		require.Equal(t, "runtime", opts.Target)
		require.Equal(t, map[string]string{"MODE": "prod", "COUNT": "3", "FLAG": "true", "EMPTY": "", "DATA": "a=b"}, opts.BuildArgs)

		cfg.Build.Args = map[string]string{"MODE": "config", "COUNT": "4"}
		require.NoError(t, flag.FromContext(ctx).Set("build-arg", "COUNT=5"))
		require.NoError(t, flag.FromContext(ctx).Set("build-target", "debug"))
		opts = options()
		require.Equal(t, "debug", opts.Target)
		require.Equal(t, map[string]string{"MODE": "config", "COUNT": "5", "FLAG": "true", "EMPTY": "", "DATA": "a=b"}, opts.BuildArgs)
		require.Equal(t, map[string]string{"MODE": "config", "COUNT": "4"}, cfg.Build.Args)
		cfg.Build.DockerBuildTarget = "configured"
		require.Equal(t, "configured", options().Target)
		require.NoError(t, flag.FromContext(ctx).Set("build-target", ""))
		require.Equal(t, "configured", options().Target)
	}
}

func TestComposeBuildCompatibility(t *testing.T) {
	for _, tc := range []struct{ name, settings string }{
		{"cache sources", "cache_from: ['example/api:latest']"},
		{"cache export", "cache_to: ['type=inline']"},
		{"labels", "labels: {tier: web}, x-extra: {key: value}"},
		{"default network", "network: default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  app: {build: {context: ., dockerfile: Dockerfile, "+tc.settings+"}}")
			require.NoError(t, os.WriteFile("nested/Dockerfile", []byte("FROM scratch"), 0o600))
			ios, _, _, stderr := iostreams.Test()
			ctx = iostreams.NewContext(ctx, ios)
			source, err := selectComposeSource(ctx, cfg)
			require.NoError(t, err)
			opts, err := validateImageInputs(ctx, cfg, source)
			require.NoError(t, err)
			expected, err := filepath.Abs("nested/Dockerfile")
			require.NoError(t, err)
			require.Equal(t, expected, opts.DockerfilePath)
			require.Contains(t, stderr.String(), "Compose build.")
		})
	}
}

func TestComposeBuildArgumentExpressions(t *testing.T) {
	for _, args := range []string{
		"{'${ARG_NAME}': value, MODE: '${MODE:-production}', API: 'pre-$USER', CFG: '$OTHER', CLI: '$OTHER', ESC: '$$USER', PRICE: '$5'}",
		"['${ARG_NAME}=value', 'MODE=${MODE:-production}', 'API=pre-$USER', 'CFG=$OTHER', 'CLI=$OTHER', 'ESC=$$USER', 'PRICE=$5']",
	} {
		ctx, cfg := composeProject(t, "  app: {build: {args: "+args+"}}")
		t.Setenv("MODE", "local-only")
		require.NoError(t, os.WriteFile("nested/Dockerfile", []byte("FROM scratch\nARG MODE=production"), 0o600))
		ios, _, _, stderr := iostreams.Test()
		ctx = iostreams.NewContext(ctx, ios)
		cfg.Build.Args = map[string]string{"CFG": "configured"}
		require.NoError(t, flag.FromContext(ctx).Set("build-arg", "CLI=explicit"))
		source, err := selectComposeSource(ctx, cfg)
		require.NoError(t, err)
		opts, err := validateImageInputs(ctx, cfg, source)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"CFG": "configured", "CLI": "explicit", "ESC": "$USER", "PRICE": "$5"}, opts.BuildArgs)
		require.Contains(t, stderr.String(), "MODE")
		require.Contains(t, stderr.String(), "API")
		require.NotContains(t, stderr.String(), "CFG")
		require.NotContains(t, stderr.String(), "CLI")
		require.NotContains(t, stderr.String(), "local-only")
		require.NotContains(t, stderr.String(), "production")
		require.NotContains(t, stderr.String(), "ARG_NAME")
	}
}

func TestComposeBuildTargetExpression(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {build: {target: '${BUILD_TARGET:-production}'}}")
	require.NoError(t, os.WriteFile("nested/Dockerfile", []byte("FROM scratch AS production"), 0o600))
	ios, _, _, stderr := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	source, err := selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	opts, err := validateImageInputs(ctx, cfg, source)
	require.NoError(t, err)
	require.Empty(t, opts.Target)
	require.Contains(t, stderr.String(), "--build-target")
	require.NotContains(t, stderr.String(), "BUILD_TARGET")
	stderr.Reset()
	require.NoError(t, flag.FromContext(ctx).Set("build-target", "runtime"))
	opts, err = validateImageInputs(ctx, cfg, source)
	require.NoError(t, err)
	require.Equal(t, "runtime", opts.Target)
	require.Empty(t, stderr.String())
}

func TestComposeInvalidBuildOptions(t *testing.T) {
	for _, option := range []string{"args: 1", "args: {NAME: [x]}", "args: [{NAME: x}]", "args: ['=bad']", "target: [stage]", "network: none", "dockerfile_inline: FROM", "unknown: value"} {
		ctx, cfg := composeProject(t, "  web: {build: {"+option+"}}")
		require.NoError(t, os.WriteFile("nested/Dockerfile", []byte("FROM scratch"), 0o600))
		_, err := prepareDeploymentImage(ctx, &flaps.App{}, cfg)
		require.ErrorContains(t, err, "Compose", option)
	}
}
