package deploy

import (
	"context"
	"encoding/json"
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
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/flyctl/internal/machine"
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

func TestComposeTaggedDigest(t *testing.T) {
	const pin = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	const image = "docker.io/gitea/gitea:28.5.0@" + pin
	ctx, cfg := composeProject(t, "  app: {image: '"+image+"'}")
	streams, _, _, stderr := iostreams.Test()
	img, err := prepareDeploymentImage(iostreams.NewContext(ctx, streams), &flaps.App{}, cfg)
	require.NoError(t, err)
	require.Equal(t, image, img.Tag)
	require.True(t, img.ExplicitPin)
	require.Contains(t, stderr.String(), "pinned to "+pin)
	require.Contains(t, stderr.String(), "Changing the tag alone")

	// A build-only Compose run with no build must not contact the resolver.
	require.NoError(t, flag.FromContext(ctx).Set("build-only", "true"))
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{})
	_, err = prepareDeploymentImage(ctx, &flaps.App{}, cfg)
	require.NoError(t, err)
}

func TestComposeDeploymentImagePins(t *testing.T) {
	const image = "docker-hub-mirror.fly.io/library/nginx:latest"
	const digest = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"
	const explicit = "nginx:latest@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ctx, cfg := composeProject(t, "  app: {image: nginx}\n  also: {image: 'docker.io/library/nginx:latest'}\n"+
		"  other: {image: 'nginx:next'}\n  external: {image: 'ghcr.io/library/nginx:latest'}\n  fixed: {image: '"+explicit+"'}")
	cfg.Deploy = &appconfig.Deploy{ReleaseCommand: "migrate"}
	md, err := stabMachineDeployment(cfg)
	require.NoError(t, err)
	md.img, md.imgPin = image, image+"@"+digest
	require.NoError(t, md.setImg(ctx))
	release, err := md.launchInputForReleaseCommand(nil)
	require.NoError(t, err)
	require.Equal(t, &map[string]string{image: digest}, release.ImagePins)
	launch, err := md.launchInputForLaunch("app", nil)
	require.NoError(t, err)
	want := &map[string]string{"nginx": digest, "docker.io/library/nginx:latest": digest}
	require.Equal(t, want, launch.ImagePins)
	images := map[string]string{}
	for _, c := range launch.Config.Containers {
		images[c.Name] = c.Image
	}
	require.Equal(t, map[string]string{
		"app": "nginx", "also": "docker.io/library/nginx:latest",
		"other": "nginx:next", "external": "ghcr.io/library/nginx:latest", "fixed": explicit,
	}, images)

	md.img, md.imgPin = image+"@"+digest, ""
	update, err := md.launchInputForUpdate(&fly.Machine{ID: "123", Config: launch.Config, Region: "iad", HostStatus: fly.HostStatusOk})
	require.NoError(t, err)
	require.Equal(t, want, update.ImagePins)
	release, err = md.launchInputForReleaseCommand(nil)
	require.NoError(t, err)
	require.Equal(t, image+"@"+digest, release.Config.Image)
	require.Empty(t, release.ImagePins)
}

func TestComposeReleaseCommand(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {image: 'example/web:1'}")
	cfg.Deploy = &appconfig.Deploy{ReleaseCommand: "migrate"}
	img, err := prepareDeploymentImage(ctx, &flaps.App{}, cfg)
	require.NoError(t, err)
	require.Empty(t, img.ImagePin())
	cfg.MergedFiles = []*fly.File{
		{GuestPath: "/config", ImageConfig: new(".")},
		{GuestPath: "/alias", ImageConfig: new("docker.io/example/web:1")},
	}
	md, err := stabMachineDeployment(cfg)
	require.NoError(t, err)
	md.img = img.Tag
	release, err := md.launchInputForReleaseCommand(nil)
	require.NoError(t, err)
	require.Equal(t, "example/web:1", release.Config.Image)
	require.Equal(t, &map[string]string{"example/web:1": "", "docker.io/example/web:1": ""}, release.ImagePins)
	require.Equal(t, img.Tag, *release.Config.Files[0].ImageConfig)
	require.Equal(t, ".", *cfg.MergedFiles[0].ImageConfig)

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
		{"reconstructed config", tools, "web:1", "web:2", fly.MachineStateStopped, true},
		{"separate tools image", tools, "web:1", "web:2", fly.MachineStateStopped, true},
		{"release with resolved digest", repo + ":web" + digest, repo + ":web", "web:2", fly.MachineStateStopped, false},
		{"same content under two tags", repo + ":tools" + digest, repo + ":web" + digest, "web:2", fly.MachineStateStopped, false},
		{"service tag changed", repo + ":web", repo + ":web", repo + ":web-v2", fly.MachineStateStopped, false},
		{"service registry changed", repo + ":web", repo + ":web", "web:2", fly.MachineStateStopped, false},
		{"first Compose deploy", repo + ":web", "", "web:2", fly.MachineStateStopped, false},
		{"removed tools and service", tools, repo + ":web", repo + ":web-v2", fly.MachineStateDestroyed, true},
		{"removed service changed registry", repo + ":web", repo + ":web", "web:2", fly.MachineStateDestroyed, false},
		{"no retained Machine", tools, "", "web:2", "", false},
		{"tools in another app's repository", "registry.fly.io/sample-2:tools", "web:1", "web:2", fly.MachineStateStopped, true},
		{"retained external tools", "example.org/tools:1", "web:1", "web:2", fly.MachineStateDestroyed, true},
		{"Docker Hub mirror", "docker-hub-mirror.fly.io/library/nginx:latest", "nginx", "nginx:2", fly.MachineStateDestroyed, false},
		{"Docker Hub primary", "registry-1.docker.io/team/web:1", "team/web:1", "team/web:2", fly.MachineStateStopped, false},
		{"Docker Hub official image", "docker-hub-mirror.fly.io/library/nginx:1", "registry-1.docker.io/nginx:1", "nginx:2", fly.MachineStateStopped, false},
		{"retained external service", "example.org/web:1" + digest, "example.org/web:1", "web:2", fly.MachineStateDestroyed, false},
		{"no retained external image", "example.org/tools:1", "", "web:2", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  app: {image: '"+tc.next+"'}")
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
			ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{ListReleasesFunc: func(_ context.Context, app string, count int) ([]uiex.Release, error) {
				require.Equal(t, "sample", app)
				require.Equal(t, 1, count)
				release := uiex.Release{ID: "latest", ImageRef: tc.previous}
				release.Config.NonCompose = tc.name == "reconstructed config"

				return []uiex.Release{release}, nil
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
			if tc.state == "" {
				require.ErrorContains(t, err, "--dockerfile")
				require.ErrorContains(t, err, "--image")
				return
			}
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

func TestComposeReleaseImageRole(t *testing.T) {
	const repo = "registry.fly.io/sample"
	for _, tc := range []struct {
		name, service, image, next string
		project                    bool
	}{
		{"same repository", "image: '" + repo + ":web'", repo + ":tools", repo + ":next", true},
		{"change repository", "image: '" + repo + ":web'", repo + ":web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "example/web:2", false},
		{"previous service build", "build: .", repo + ":built", "example/web:2", false},
		{"external tools", "image: 'example/web:1'", "example/tools:1", "example/web:2", true},
		{"external service", "image: 'example/web:1'", "example/web:1", "example/web:2", false},
		{"resolved Docker Hub service", "image: nginx", "docker-hub-mirror.fly.io/library/nginx:latest@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "nginx:2", false},
		{"different registry", "image: 'ghcr.io/team/web:1'", "docker-hub-mirror.fly.io/team/web:1", "team/web:2", true},
		{"different tag", "image: 'team/web:1'", "docker-hub-mirror.fly.io/team/web:tools", "team/web:2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  app: {"+tc.service+"}")
			ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
			md, err := stabMachineDeployment(cfg)
			require.NoError(t, err)
			cfg.Build.Args = map[string]string{"MODE": "production"}
			md.img = tc.image
			require.NoError(t, md.setImg(ctx))
			var latest uiex.Release
			var saved fly.Definition
			client := &mock.UiexClient{
				CreateReleaseFunc: func(_ context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error) {
					data, err := json.Marshal(req.Definition)
					require.NoError(t, err)
					original, err := json.Marshal(cfg)
					require.NoError(t, err)
					require.NoError(t, json.Unmarshal(data, &saved))
					var stored fly.Definition
					require.NoError(t, json.Unmarshal(data, &stored))
					const key = "flyctl_compose_project_image"
					require.NotContains(t, stored, key)
					build, ok := stored["build"].(map[string]any)
					require.True(t, ok)
					require.Equal(t, tc.project, build[key])
					delete(build, key)
					rest, err := json.Marshal(stored)
					require.NoError(t, err)
					require.JSONEq(t, string(original), string(rest))
					response, err := json.Marshal(map[string]any{"config": req.Definition, "image_ref": req.Image, "id": "release", "status": "complete"})
					require.NoError(t, err)
					latest = uiex.Release{}
					require.NoError(t, json.Unmarshal(response, &latest))
					require.Equal(t, new(tc.project), latest.Config.Build.ComposeProjectImage)

					return &latest, nil
				},
				ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
					return []uiex.Release{latest}, nil
				},
			}
			md.uiexClient = client
			require.NoError(t, md.createReleaseInBackend(ctx))
			// Restart the same release without a checkout, then lose all Machines.
			require.NoError(t, os.Rename("nested/compose.yml", "moved.yml"))
			reloaded, err := appconfig.FromDefinition(&saved)
			require.NoError(t, err)
			local, err := reloaded.MarshalAsTOML()
			require.NoError(t, err)
			require.NotContains(t, string(local), "flyctl_compose_project_image")
			md, err = stabMachineDeployment(reloaded)
			require.NoError(t, err)
			md.uiexClient = client
			md.restartOnly = true
			md.img = ""
			require.NoError(t, md.setImg(ctx))
			require.NoError(t, md.createReleaseInBackend(ctx))
			require.NoError(t, os.WriteFile("nested/compose.yml", []byte("services:\n  app: {image: '"+tc.next+"'}\n"), 0o600))
			ctx = uiexutil.NewContextWithClient(ctx, client)
			source, err := selectComposeSource(ctx, cfg)
			require.NoError(t, err)
			if tc.project {
				require.Zero(t, source)
			} else {
				require.Equal(t, tc.next, source.image)
			}
		})
	}
}

func TestComposeIncompleteRelease(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {image: 'registry.fly.io/sample:web'}")
	ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
	require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
	last := &uiex.Release{ID: "good", Status: "complete", ImageRef: "registry.fly.io/sample:tools"}
	current := uiex.Release{ID: "attempt", Status: "failed", ImageRef: "elsewhere/web:1"}
	var lookupErr error
	client := &mock.UiexClient{
		ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) { return []uiex.Release{current}, nil },
		GetCurrentReleaseFunc: func(_ context.Context, app string) (*uiex.Release, error) {
			require.Equal(t, "sample", app)
			return last, lookupErr
		},
	}
	ctx = uiexutil.NewContextWithClient(ctx, client)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(_ context.Context, app, q string) ([]*fly.Machine, error) {
		require.Equal(t, "sample", app)
		if (q == "" || q == "include_deleted=true&metadata.fly_platform_version=v2") && current.Status != "running" {
			// A stopped canary and a discarded green Machine never served the app.
			trial := func(state, canary string) *fly.Machine {
				return &fly.Machine{State: state, Config: &fly.MachineConfig{Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyReleaseId:       "attempt",
					fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
					"fly_canary": canary,
				}}}
			}

			green := trial(fly.MachineStateStarted, "")
			green.Cordoned = true
			green.Config.Metadata[flyctlBGLaunchIDMetadataKey] = "green"

			return []*fly.Machine{trial(fly.MachineStateStopped, "true"), trial(fly.MachineStateDestroyed, ""), green}, nil
		}
		id := "good"
		if current.Status == "running" {
			require.Empty(t, q)
			id = "attempt"
		} else {
			require.Equal(t, "include_deleted=true&metadata.fly_release_id="+id, q)
		}

		return []*fly.Machine{{State: fly.MachineStateStopped, Config: &fly.MachineConfig{
			Metadata: map[string]string{
				fly.MachineConfigMetadataKeyFlyReleaseId:       id,
				fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
				flyctlBGLaunchIDMetadataKey:                    "green",
			},
			Containers: []*fly.ContainerConfig{{Name: "app", Image: "registry.fly.io/sample:web"}},
		}}}, nil
	}})
	source, err := selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Zero(t, source)
	// A failed attempt without a completed release or usable app Machine
	// is ambiguous even when the Compose service has an image.
	last = nil
	img, err := prepareDeploymentImage(ctx, &flaps.App{Name: cfg.AppName}, cfg)
	require.ErrorIs(t, err, errUnknownComposeImage)
	require.Nil(t, img)
	lookupErr = context.DeadlineExceeded
	_, err = selectComposeSource(ctx, cfg)
	require.ErrorIs(t, err, lookupErr)
	// An updated Machine outranks a stale "running" release status.
	current.Status = "running"
	source, err = selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Zero(t, source, "the deployed external image is separate from the service")

	current.ImageRef = "registry.fly.io/sample:web"
	source, err = selectComposeSource(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, current.ImageRef, source.image)
}

func TestComposeRestartAfterFailedDeploy(t *testing.T) {
	const tools, service = "registry.fly.io/sample:tools", "registry.fly.io/sample:web"
	for _, tc := range []struct {
		name, previous, attempt string
		project, updated        bool
	}{
		{"preserve tools", tools, service, true, false},
		{"preserve service", service, tools, false, false},
		{"partial rollout", tools, service, true, true},
		{"legacy restart", tools, service, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  app: {image: '"+service+"'}")
			ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
			md, err := stabMachineDeployment(cfg.WithoutLocalSources())
			require.NoError(t, err)
			md.app.Name = cfg.AppName
			md.restartOnly, md.img = true, ""
			last := uiex.Release{ID: "last", Status: "complete", ImageRef: tc.previous}
			last.Config.Build.ComposeProjectImage = new(tc.project)
			attempt := uiex.Release{ID: "attempt", Status: "failed", ImageRef: tc.attempt}
			attempt.Config.Build.ComposeProjectImage = new(!tc.project)
			if tc.name == "legacy restart" {
				last.Config = uiex.ReleaseConfig{}
				attempt.Config = uiex.ReleaseConfig{NonCompose: true}
			}
			deployed := last
			if tc.updated {
				deployed = attempt
			}
			orig := &fly.Machine{ID: "app", State: fly.MachineStateStopped, Config: &fly.MachineConfig{
				Image: deployed.ImageRef, Containers: []*fly.ContainerConfig{{Name: "app", Image: service}},
				Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: deployed.ID, fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2},
			}}
			md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, []*fly.Machine{orig}, true)
			md.uiexClient = &mock.UiexClient{
				ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) { return []uiex.Release{attempt}, nil },
				GetCurrentReleaseFunc: func(context.Context, string) (*uiex.Release, error) {
					require.False(t, tc.updated)

					return &last, nil
				},
			}
			require.NoError(t, md.setImg(ctx))
			input, err := md.launchInputForRestart(orig)
			require.NoError(t, err)
			require.Equal(t, input.Config.Image, md.img)
			require.Equal(t, new(deployed.ImageRef == tools), md.composeProjectImage)
		})
	}
}

func TestComposeRestartUnavailableRelease(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {image: 'web:1'}")
	ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
	cfg.MarkStoredRelease()
	md, err := stabMachineDeployment(cfg)
	require.NoError(t, err)
	md.app.Name = cfg.AppName
	md.restartOnly, md.img = true, ""
	unreachable := &fly.Machine{ID: "missing", HostStatus: fly.HostStatusUnreachable, IncompleteConfig: &fly.MachineConfig{
		Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2, fly.MachineConfigMetadataKeyFlyReleaseId: "old"},
	}}
	md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, []*fly.Machine{unreachable}, true)
	var lookupErr, listErr error
	md.uiexClient = &mock.UiexClient{
		ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
			if listErr != nil {
				return nil, listErr
			}
			return []uiex.Release{{ID: "attempt", Status: "failed", ImageRef: "web:2"}}, nil
		},
		GetCurrentReleaseFunc: func(context.Context, string) (*uiex.Release, error) { return nil, lookupErr },
	}
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
		return []*fly.Machine{unreachable}, nil
	}})
	var noRelease *NoCurrentReleaseError
	require.ErrorAs(t, md.setImg(ctx), &noRelease)
	require.False(t, noRelease.NoLaunchMachines)
	lookupErr = context.DeadlineExceeded
	require.ErrorIs(t, md.setImg(ctx), lookupErr)
	require.Empty(t, md.img)
	reachable := &fly.Machine{ID: "available", State: fly.MachineStateStarted, Config: &fly.MachineConfig{
		Image: "web:1", Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2},
	}}
	canary := &fly.Machine{ID: "canary", Config: &fly.MachineConfig{Image: "web:2", Metadata: map[string]string{"fly_canary": "true"}}}
	staged := &fly.Machine{ID: "staged", Cordoned: true, State: fly.MachineStateStopped, Config: &fly.MachineConfig{Image: "web:2", Containers: []*fly.ContainerConfig{{Name: "app", Image: "web:2"}}, Metadata: map[string]string{
		fly.MachineConfigMetadataKeyFlyReleaseId:       "attempt",
		fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
		composeReplacementReleaseKey:                   "attempt",
	}}}
	md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, []*fly.Machine{unreachable, canary, staged, reachable}, true)
	// A Machine with no release ID cannot resolve a failed lookup of the last completed release.
	require.ErrorIs(t, md.setImg(ctx), lookupErr)
	require.Empty(t, md.img)
	require.Nil(t, md.composeProjectImage)

	// A successful lookup with no completed release still allows the Machine fallback.
	lookupErr = nil
	require.NoError(t, md.setImg(ctx))
	require.Equal(t, "web:1", md.img)
	require.Nil(t, md.composeProjectImage)

	// Even the initial list can fail. A staged replacement is still
	// distinguishable without release data or an update retry ID.
	md.img, listErr = "", context.DeadlineExceeded
	require.NoError(t, md.setImg(ctx))
	require.Equal(t, "web:1", md.img)

	// An ordinary in-place update may carry a retry ID and be manually cordoned.
	md.img = ""
	staged.Config.Metadata[composeReplacementReleaseKey] = "older"
	staged.Config.Metadata[deployUpdateIDMetadataKey] = "update"
	// Mixed images cannot identify the release without the backend.
	require.ErrorIs(t, md.setImg(ctx), listErr)
	require.Empty(t, md.img)
	md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, []*fly.Machine{unreachable, canary, staged}, true)
	require.NoError(t, md.setImg(ctx))
	require.Equal(t, "web:2", md.img)
	require.Equal(t, new(false), md.composeProjectImage)

	md.img = ""
	staged.Config.Image = "registry.fly.io/sample:tools"
	require.NoError(t, md.setImg(ctx))
	require.Equal(t, new(true), md.composeProjectImage)

	// The same external tools image may be marked or legacy. Without
	// the release, we cannot decide which Dockerfile behavior to save.
	md.img, md.composeProjectImage = "", nil
	staged.Config.Image = "example.com/tools:1"
	require.ErrorIs(t, md.setImg(ctx), listErr)
	require.Empty(t, md.img)
	require.Nil(t, md.composeProjectImage)
}

func TestComposeUpdateAfterBlueGreen(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {image: 'web:2'}")
	md, err := stabMachineDeployment(cfg)
	require.NoError(t, err)
	md.releaseId, md.img = "rolling", "web:2"
	require.NoError(t, md.setImg(ctx))
	old := &fly.Machine{ID: "app", State: fly.MachineStateStopped, HostStatus: fly.HostStatusOk, Cordoned: true, Config: &fly.MachineConfig{
		Image:      "web:1",
		Containers: []*fly.ContainerConfig{{Name: "app", Image: "web:1"}},
		Metadata: map[string]string{
			fly.MachineConfigMetadataKeyFlyReleaseId:       "previous",
			fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
			flyctlBGLaunchIDMetadataKey:                    "prior-green",
		},
	}}
	update, err := md.launchInputForUpdate(old)
	require.NoError(t, err)
	require.False(t, update.RequiresReplacement)
	require.Equal(t, "prior-green", old.Config.Metadata[flyctlBGLaunchIDMetadataKey])
	updated := *old
	updated.Config = update.Config
	require.True(t, composeReleaseMachine(&updated, &uiex.Release{ID: "rolling", Status: "failed"}))
}

func TestComposeConsecutiveReleases(t *testing.T) {
	const tools, web = "registry.fly.io/sample:tools", "example.com/web:1"
	for _, tc := range []struct {
		name, previous, applied string
		project                 bool
	}{
		{"keep tools", web, tools, true},
		{"keep service", tools, web, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  app: {image: '"+web+"'}")
			ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
			done := uiex.Release{ID: "done", Status: "complete", ImageRef: tc.previous}
			// The rollout succeeded but its final status update was lost.
			applied := uiex.Release{ID: "applied", Status: "running", ImageRef: tc.applied}
			applied.Config.Build.ComposeProjectImage = new(tc.project)
			failed := uiex.Release{ID: "failed", Status: "failed", ImageRef: tc.previous}
			history := []uiex.Release{failed, applied, done}
			current := &done
			var historyErr, currentErr, listErr error
			client := &mock.UiexClient{
				ListReleasesFunc: func(_ context.Context, _ string, limit int) ([]uiex.Release, error) {
					require.Positive(t, limit)
					if listErr != nil {
						return nil, listErr
					}
					if limit > 1 && historyErr != nil {
						return nil, historyErr
					}

					return history[:min(limit, len(history))], nil
				},
				GetCurrentReleaseFunc: func(context.Context, string) (*uiex.Release, error) {
					if currentErr != nil {
						return nil, currentErr
					}

					return current, nil
				},
			}
			ctx = uiexutil.NewContextWithClient(ctx, client)
			app := func(r uiex.Release) *fly.Machine {
				return &fly.Machine{ID: r.ID, State: fly.MachineStateStopped, Config: &fly.MachineConfig{
					Image: r.ImageRef, Containers: []*fly.ContainerConfig{{Name: "app", Image: web}},
					Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: r.ID,
						fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2},
				}}
			}
			old, live, trial := app(done), app(applied), app(failed)
			trial.Config.Metadata["fly_canary"] = "true"
			old.Config.Metadata[fly.MachineConfigMetadataKeyFlyReleaseVersion] = "999"
			for _, machines := range [][]*fly.Machine{{old, trial, live}, {live, trial, old}} {
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
						return machines, nil
					},
				})
				source, err := selectComposeSource(ctx, cfg)
				require.NoError(t, err)
				require.Equal(t, tc.project, source.image == "")
				md, err := stabMachineDeployment(cfg)
				require.NoError(t, err)
				md.restartOnly, md.img, md.uiexClient = true, "", client
				md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, machines, true)
				require.NoError(t, md.setImg(ctx))
				require.Equal(t, tc.applied, md.img)
				require.Equal(t, new(tc.project), md.composeProjectImage)

				md.img, currentErr = "", context.DeadlineExceeded
				require.NoError(t, md.setImg(ctx))
				require.Equal(t, tc.applied, md.img)
				require.Equal(t, new(tc.project), md.composeProjectImage)
				md.img, listErr = "", context.DeadlineExceeded
				require.ErrorIs(t, md.setImg(ctx), listErr)
				require.Empty(t, md.img)
				currentErr, listErr = nil, nil
			}
			t.Run("after scaling to zero", func(t *testing.T) {
				m := app(applied)
				m.State = fly.MachineStateDestroyed
				var retainedErr error
				var active []*fly.Machine
				ctx := flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(_ context.Context, app, q string) ([]*fly.Machine, error) {
					require.Equal(t, "sample", app)
					if q == "" {
						return active, nil
					}
					require.Equal(t, "include_deleted=true&metadata.fly_platform_version=v2", q)

					return []*fly.Machine{m}, retainedErr
				}})
				check := func(wantErr error) {
					t.Helper()
					source, err := selectComposeSource(ctx, cfg)
					require.ErrorIs(t, err, wantErr)
					if wantErr == nil {
						require.Equal(t, tc.project, source.image == "")
					}
					md, err := stabMachineDeployment(cfg)
					require.NoError(t, err)
					md.app.Name, md.img, md.restartOnly, md.uiexClient = cfg.AppName, "", true, client
					require.ErrorIs(t, md.setImg(ctx), wantErr)
					if wantErr == nil {
						require.Equal(t, tc.applied, md.img)
						require.Equal(t, new(tc.project), md.composeProjectImage)
					} else {
						require.Empty(t, md.img)
					}
				}
				history = []uiex.Release{applied, done}
				check(nil)
				history = []uiex.Release{failed, applied, done}
				check(nil)
				history[1].Config = uiex.ReleaseConfig{}
				check(nil)
				history[1] = applied
				for _, status := range []string{"failed", "interrupted"} {
					history[1].Status = status
					check(nil)
				}
				// Temporary Machines must not hide the app's retained record, even before the first complete release.
				current = nil
				history = []uiex.Release{history[1]}
				check(nil)
				console := app(applied)
				console.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup] = fly.MachineProcessGroupFlyAppConsole
				active = []*fly.Machine{console}
				check(nil)
				current, active = &done, nil
				history = []uiex.Release{failed, applied, done}
				retainedErr = context.DeadlineExceeded
				check(retainedErr)
				retainedErr = nil
				m.Config.Metadata["fly_canary"] = "true"
				check(errUnknownComposeImage)
				delete(m.Config.Metadata, "fly_canary")
				m.Config.Metadata[flyctlBGLaunchIDMetadataKey] = "green"
				check(errUnknownComposeImage)
				m.State, m.Cordoned = fly.MachineStateStopped, true
				check(errUnknownComposeImage)
				delete(m.Config.Metadata, flyctlBGLaunchIDMetadataKey)
				m.Config.Metadata[composeReplacementReleaseKey] = applied.ID
				check(errUnknownComposeImage)
			})

			// A truncated or unavailable history must not select a random Machine.
			history = append([]uiex.Release{failed}, make([]uiex.Release, 24)...)
			history = append(history, applied, done)
			_, err := selectComposeSource(ctx, cfg)
			require.ErrorContains(t, err, "--dockerfile")
			md, err := stabMachineDeployment(cfg)
			require.NoError(t, err)
			md.restartOnly, md.img, md.uiexClient = true, "", client
			md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, []*fly.Machine{old, live}, true)
			require.ErrorContains(t, md.setImg(ctx), "--dockerfile")
			historyErr = context.DeadlineExceeded
			require.ErrorIs(t, md.setImg(ctx), historyErr)
			require.Empty(t, md.img)
		})
	}
}

func TestRestartAfterBuildConfigChangedAtZero(t *testing.T) {
	ctx, _ := composeProject(t, "  app: {image: 'example.com/web:1'}")
	latest := uiex.Release{ID: "attempt", Status: "failed", ImageRef: "example.com/web:1"}
	done := uiex.Release{ID: "done", Status: "complete", ImageRef: "registry.fly.io/sample:tools"}
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { return nil, nil }})
	md, err := stabMachineDeployment(&appconfig.Config{AppName: "sample"})
	require.NoError(t, err)
	md.app.Name, md.img, md.restartOnly = "sample", "", true
	md.uiexClient = &mock.UiexClient{
		ListReleasesFunc: func(_ context.Context, _ string, limit int) ([]uiex.Release, error) {
			return []uiex.Release{latest, done}[:min(limit, 2)], nil
		},
	}
	require.NoError(t, md.setImg(ctx))
	require.Equal(t, latest.ImageRef, md.img)
	require.Nil(t, md.composeProjectImage)
	md.img = ""
	latest.Status = "running"
	require.NoError(t, md.setImg(ctx))
	require.Equal(t, latest.ImageRef, md.img)
	require.Nil(t, md.composeProjectImage)
	md.img = ""
	latest.Status = "failed"
	done.Config.Build.ComposeProjectImage = new(true)
	require.NoError(t, md.setImg(ctx))
	require.Equal(t, done.ImageRef, md.img)
	require.Equal(t, new(true), md.composeProjectImage)
	for _, cfg := range []*appconfig.Config{
		{MachineConfig: "machine.json"},
		{Experimental: &appconfig.Experimental{MachineConfig: "machine.json"}},
	} {
		md.appConfig, md.img = cfg, ""
		require.NoError(t, md.setImg(ctx))
		require.Equal(t, done.ImageRef, md.img)
		require.Equal(t, new(true), md.composeProjectImage)
	}
	md.appConfig, md.img = &appconfig.Config{AppName: "sample"}, ""
	require.NoError(t, json.Unmarshal([]byte(`{"app":"sample","build":{"compose":{"file":"compose.yml"}}}`), &done.Config))
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(_ context.Context, _ string, q string) ([]*fly.Machine, error) {
		if q == "include_deleted=true&metadata.fly_platform_version=v2" {
			return nil, nil
		}
		require.Equal(t, "include_deleted=true&metadata.fly_release_id=done", q)

		return nil, nil
	}})
	require.ErrorIs(t, md.setImg(ctx), errUnknownComposeImage)
	require.Empty(t, md.img)
}

func TestRestartMachineConfigContainers(t *testing.T) {
	ctx, _ := composeProject(t, "  app: {image: 'web:1'}")
	for _, cfg := range []*appconfig.Config{
		{MachineConfig: "machine.json"},
		{Experimental: &appconfig.Experimental{MachineConfig: "machine.json"}},
	} {
		md, err := stabMachineDeployment(cfg)
		require.NoError(t, err)
		app := &fly.Machine{ID: "app", Config: &fly.MachineConfig{
			Image: "web:1", Containers: []*fly.ContainerConfig{{Name: "app", Image: "web:1"}},
			Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: "old", fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2},
		}}
		md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, []*fly.Machine{app}, true)
		latest := uiex.Release{ID: "old", ImageRef: "web:1", Status: "complete"}
		md.uiexClient = &mock.UiexClient{ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) { return []uiex.Release{latest}, nil }}
		md.restartOnly, md.img = true, ""
		require.NoError(t, md.setImg(ctx))
		require.Equal(t, latest.ImageRef, md.img)
		require.Nil(t, md.composeProjectImage)

		md.img = ""
		latest = uiex.Release{ID: "attempt", ImageRef: "web:2", Status: "failed"}
		require.NoError(t, md.setImg(ctx))
		require.Equal(t, latest.ImageRef, md.img)
		require.Nil(t, md.composeProjectImage)
	}
}

func TestComposeReconstructedRestart(t *testing.T) {
	const tools, web = "registry.fly.io/sample:tools", "registry.fly.io/sample:web"
	for _, tc := range []struct {
		name, image         string
		emptyBuild, project bool
	}{
		{"tools", tools, false, true},
		{"service", web, false, false},
		{"older client dropped marker", tools, true, true},
		{"unmarked external tools", "example.com/other:1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := tc.image
			ctx, cfg := composeProject(t, "  app: {image: 'example.com/web:next'}")
			ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
			require.NoError(t, os.WriteFile("Dockerfile", []byte("FROM tools"), 0o600))
			original := &fly.Machine{ID: "app", State: fly.MachineStateStarted, Config: &fly.MachineConfig{
				Image: image, Containers: []*fly.ContainerConfig{{Name: "app", Image: web}},
				Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: "old", fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2},
			}}
			ms := machine.NewMachineSet(nil, iostreams.FromContext(ctx), "sample", []*fly.Machine{original}, true)
			remote, _, err := appconfig.FromAppAndMachineSet(ctx, "sample", ms)
			require.NoError(t, err)
			require.Nil(t, remote.Build)
			latest := uiex.Release{ID: "old", Status: "complete", ImageRef: image}
			if tc.emptyBuild {
				require.NoError(t, json.Unmarshal([]byte(`{"app":"sample","build":{}}`), &latest.Config))
				require.True(t, latest.Config.NonCompose)
			}
			client := &mock.UiexClient{
				ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) { return []uiex.Release{latest}, nil },
				CreateReleaseFunc: func(_ context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error) {
					raw, err := json.Marshal(req.Definition)
					require.NoError(t, err)
					latest = uiex.Release{ID: "restart", Status: "complete", ImageRef: req.Image}
					require.NoError(t, json.Unmarshal(raw, &latest.Config))
					return &latest, nil
				},
			}
			md, err := stabMachineDeployment(remote)
			require.NoError(t, err)
			md.app.Name = cfg.AppName
			md.restartOnly, md.img, md.machineSet, md.uiexClient = true, "", ms, client
			require.NoError(t, md.setImg(ctx))
			require.NoError(t, md.createReleaseInBackend(ctx))
			require.Equal(t, new(tc.project), latest.Config.Build.ComposeProjectImage)
			require.Nil(t, remote.Build)
			// After scale-to-zero there need not be any retained Machines.
			ctx = uiexutil.NewContextWithClient(ctx, client)
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { return nil, nil }})
			source, err := selectComposeSource(ctx, cfg)
			require.NoError(t, err)
			require.Equal(t, tc.project, source.image == "")
		})
	}
}

func TestComposeRestartMissingEvidence(t *testing.T) {
	ctx, cfg := composeProject(t, "  app: {image: 'web:next'}")
	md, err := stabMachineDeployment(cfg)
	require.NoError(t, err)
	md.app.Name, md.img, md.restartOnly = cfg.AppName, "", true
	available := &fly.Machine{ID: "older", Config: &fly.MachineConfig{
		Image: "web:1", Containers: []*fly.ContainerConfig{{Image: "web:1"}},
		Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseId: "other", fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2},
	}}
	md.machineSet = machine.NewMachineSet(nil, iostreams.FromContext(ctx), md.app.Name, []*fly.Machine{available}, true)
	md.uiexClient = &mock.UiexClient{ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
		return []uiex.Release{{ID: "old", Status: "complete", ImageRef: "registry.fly.io/sample:tools"}}, nil
	}}
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { return nil, context.DeadlineExceeded }})
	err = md.setImg(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, errUnknownComposeImage)
	require.Empty(t, md.img)
}

func TestComposeLegacyRestartAtZero(t *testing.T) {
	const tools, web = "registry.fly.io/sample:tools", "registry.fly.io/sample:web"
	for _, tc := range []struct {
		name, image, machineImage string
		role                      *bool
	}{
		{"unknown", tools, "", nil},
		{"unknown external", "example.com/tools:1", "", nil},
		{"metadata only", tools, "", nil},
		{"failed tools deployment", tools, web, nil},
		{"failed service deployment", web, tools, nil},
		{"different tools tags", tools, "registry.fly.io/sample:tools-2", new(true)},
		{"retained tools", tools, tools, new(true)},
		{"retained service", web, web, new(false)},
		{"retained external tools", "example.com/tools:1", "example.com/tools:1", new(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := composeProject(t, "  app: {image: 'web:next'}")
			ctx = config.NewContext(ctx, &config.Config{RegistryHost: "registry.fly.io"})
			cfg.MarkStoredRelease()
			t.Chdir(t.TempDir())
			app := &flaps.App{Name: "sample", Status: "suspended"}
			latest := uiex.Release{ID: "old", Status: "complete", ImageRef: tc.image}
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListFlyAppsMachinesFunc: func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) { return nil, nil, nil },
				ListActiveFunc:          func(context.Context, string) ([]*fly.Machine, error) { return nil, nil },
				ListFunc: func(_ context.Context, name, q string) ([]*fly.Machine, error) {
					require.Equal(t, app.Name, name)
					require.Equal(t, "include_deleted=true&metadata.fly_release_id=old", q)
					if tc.machineImage == "" && tc.name != "metadata only" {
						return nil, nil
					}
					mc := &fly.MachineConfig{Metadata: map[string]string{
						fly.MachineConfigMetadataKeyFlyReleaseId:       latest.ID,
						fly.MachineConfigMetadataKeyFlyPlatformVersion: fly.MachineFlyPlatformVersion2,
					}}
					if tc.machineImage != "" {
						mc.Image = tc.machineImage
						mc.Containers = []*fly.ContainerConfig{{Name: "app", Image: web}}
					}

					return []*fly.Machine{{ID: "old-machine", State: fly.MachineStateDestroyed, Config: mc}}, nil
				},
			})
			created := 0
			var saved uiex.ReleaseConfig
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) { return []uiex.Release{latest}, nil },
				CreateReleaseFunc: func(_ context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error) {
					created++
					require.Equal(t, tc.image, req.Image)
					body, err := json.Marshal(req.Definition)
					require.NoError(t, err)
					require.NoError(t, json.Unmarshal(body, &saved))

					return &uiex.Release{ID: "restart"}, nil
				},
			})
			_, err := NewMachineDeployment(appconfig.WithConfig(ctx, cfg), MachineDeploymentArgs{App: app, RestartOnly: true})
			if tc.role == nil {
				require.Zero(t, created)
				require.ErrorIs(t, err, errUnknownComposeImage)

				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, created)
			require.Equal(t, tc.role, saved.Build.ComposeProjectImage)
		})
	}
}
