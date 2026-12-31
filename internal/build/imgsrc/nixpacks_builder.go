package imgsrc

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/proxy"
	"github.com/superfly/flyctl/terminal"
)

const (
	nixpacksVersion            = "1.41.0"
	maxNixpacksArchiveSize     = 16 << 20
	maxNixpacksExecutableSize  = 64 << 20
	nixpacksReleaseURLTemplate = "https://github.com/railwayapp/nixpacks/releases/download/v%s/%s"
)

type nixpacksRelease struct {
	asset  string
	sha256 string
}

var nixpacksReleases = map[string]nixpacksRelease{
	"darwin/amd64": {"nixpacks-v1.41.0-x86_64-apple-darwin.tar.gz", "56bf48d4defe652368eaa39573e8d09fc1dd518ad414d63f8d30d3df05c6e421"},
	"darwin/arm64": {"nixpacks-v1.41.0-aarch64-apple-darwin.tar.gz", "0c6799690ad0b7328691fe3e457ec93ddc250ab229b7422fe8d8cb6ecc72a70c"},
	"linux/386":    {"nixpacks-v1.41.0-i686-unknown-linux-musl.tar.gz", "9881927d3b697916612fa6f446aa24aa89ecf857289e15ed20c053c5324ae5a6"},
	"linux/amd64":  {"nixpacks-v1.41.0-x86_64-unknown-linux-musl.tar.gz", "0f55de7874507b9cf7502113120bd96f2ab6979f78d10eaf2eb2ade9207b3af6"},
	"linux/arm":    {"nixpacks-v1.41.0-arm-unknown-linux-musleabihf.tar.gz", "8fe8ae62f6c3d4bb60c02471b8cf39add8bf21a5bd29abc71a8d79c731b85dc8"},
	"linux/arm64":  {"nixpacks-v1.41.0-aarch64-unknown-linux-musl.tar.gz", "912bd02dd2bb6f9c3a9ed965fe8a68b4aa318dc7a2546e2eca6f2806a894ba39"},
}

var nixpacksHTTPClient = &http.Client{
	CheckRedirect: checkNixpacksRedirect,
}

func checkNixpacksRedirect(req *http.Request, _ []*http.Request) error {
	if req.URL.Scheme != "https" || (req.URL.Hostname() != "github.com" && req.URL.Hostname() != "release-assets.githubusercontent.com") {
		return fmt.Errorf("refusing Nixpacks release redirect to %s", req.URL.Redacted())
	}

	return nil
}

type nixpacksBuilder struct {
	provisioner *Provisioner
}

func (*nixpacksBuilder) Name() string {
	return "Nixpacks"
}

func ensureNixpacksBinary(ctx context.Context, _ *iostreams.IOStreams) error {
	confDir := flyctl.ConfigDir()
	binDir := path.Join(confDir, "bin")

	_, err := os.Stat(filepath.Join(binDir, "nixpacks"))
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return errors.Wrapf(err, "could not create directory at %s", binDir)
	}

	release, ok := nixpacksReleases[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return fmt.Errorf("automatic Nixpacks installation is not supported on %s/%s", runtime.GOOS, runtime.GOARCH)
	}

	return installNixpacksRelease(ctx, binDir, release)
}

func installNixpacksRelease(ctx context.Context, binDir string, release nixpacksRelease) error {
	downloadURL := fmt.Sprintf(nixpacksReleaseURLTemplate, nixpacksVersion, url.PathEscape(release.asset))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := nixpacksHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() // skipcq: GO-S2307
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading Nixpacks %s: %s", nixpacksVersion, resp.Status)
	}
	if resp.Request.URL.Scheme != "https" || resp.Request.URL.Hostname() != "release-assets.githubusercontent.com" {
		return fmt.Errorf("unexpected Nixpacks release origin %q", resp.Request.URL.Hostname())
	}
	if resp.ContentLength > maxNixpacksArchiveSize {
		return fmt.Errorf("Nixpacks release archive exceeds %d bytes", maxNixpacksArchiveSize)
	}

	archive, err := io.ReadAll(io.LimitReader(resp.Body, maxNixpacksArchiveSize+1))
	if err != nil {
		return err
	}
	if len(archive) > maxNixpacksArchiveSize {
		return fmt.Errorf("Nixpacks release archive exceeds %d bytes", maxNixpacksArchiveSize)
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != release.sha256 {
		return fmt.Errorf("Nixpacks release archive checksum mismatch")
	}

	executable, err := extractNixpacksExecutable(archive)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(binDir, ".nixpacks-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o700); err != nil {
		_ = tmp.Close()

		return err
	}
	if _, err := tmp.Write(executable); err != nil {
		_ = tmp.Close()

		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmpPath, filepath.Join(binDir, "nixpacks"))
}

func extractNixpacksExecutable(archive []byte) ([]byte, error) {
	gzipReader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer gzipReader.Close() // skipcq: GO-S2307

	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("Nixpacks release archive does not contain the nixpacks executable")
		}
		if err != nil {
			return nil, err
		}
		if path.Base(header.Name) != "nixpacks" || header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size < 0 || header.Size > maxNixpacksExecutableSize {
			return nil, fmt.Errorf("Nixpacks executable exceeds %d bytes", maxNixpacksExecutableSize)
		}

		return io.ReadAll(io.LimitReader(tarReader, maxNixpacksExecutableSize+1))
	}
}

func (b *nixpacksBuilder) Run(ctx context.Context, dockerFactory *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error) {
	build.BuildStart()
	if !dockerFactory.mode.IsAvailable() {
		note := "docker daemon not available, skipping"
		terminal.Debug(note)
		build.BuildFinish()

		return nil, note, nil
	}

	if err := ensureNixpacksBinary(ctx, streams); err != nil {
		build.BuildFinish()

		return nil, "", errors.Wrap(err, "could not install nixpacks")
	}

	build.BuilderInitStart()
	docker, err := dockerFactory.buildFn(ctx, build)
	if err != nil {
		build.BuilderInitFinish()
		build.BuildFinish()

		return nil, "", err
	}
	defer docker.Close() // skipcq: GO-S2307

	dockerHost := docker.DaemonHost()

	if dockerFactory.IsRemote() {
		var replacement *BuilderReplacement
		if dockerFactory.usesRecreatableBuilder() {
			replacement = dockerFactory.session.replacement
		}
		machine, app, err := b.provisioner.EnsureBuilder(ctx, os.Getenv("FLY_REMOTE_BUILDER_REGION"), replacement)
		if err != nil {
			return nil, "", err
		}
		remoteHost := machine.PrivateIP

		if remoteHost == "" {
			build.BuilderInitFinish()
			build.BuildFinish()

			return nil, "", fmt.Errorf("could not find machine IP")
		}

		_, dialer, err := agent.BringUpAgentOrgSlug(ctx, dockerFactory.apiClient, app.Organization.Slug, "", false)
		if err != nil {
			build.BuilderInitFinish()
			build.BuildFinish()

			return nil, "", err
		}

		tmpdir, err := os.MkdirTemp("", "")
		if err != nil {
			build.BuilderInitFinish()
			build.BuildFinish()

			return nil, "", err
		}

		defer os.RemoveAll(tmpdir)

		sockPath := filepath.Join(tmpdir, "docker.sock")

		params := &proxy.ConnectParams{
			Ports:            []string{sockPath, "2375"},
			AppName:          app.Name,
			OrganizationSlug: app.Organization.Slug,
			Dialer:           dialer,
			PromptInstance:   false,
			RemoteHost:       remoteHost,
		}

		dockerHost = fmt.Sprintf("unix://%s", sockPath)

		server, err := proxy.NewServer(ctx, params)
		if err != nil {
			build.BuilderInitFinish()
			build.BuildFinish()

			return nil, "", err
		}

		go server.ProxyServer(ctx)
		time.Sleep(50 * time.Millisecond)
	}

	defer clearDeploymentTags(ctx, docker, opts.Tag)
	build.BuilderInitFinish()

	build.ImageBuildStart()
	confDir := flyctl.ConfigDir()
	nixpacksPath := filepath.Join(confDir, "bin", "nixpacks")

	nixpacksArgs := []string{"build", "--name", opts.Tag, opts.WorkingDir}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "NIXPACKS_") {
			nixpacksArgs = append(nixpacksArgs, "--env", kv)
		}
	}

	terminal.Debugf("calling nixpacks at %s with args: %v and docker host: %s", nixpacksPath, nixpacksArgs, dockerHost)

	cmd := exec.CommandContext(ctx, nixpacksPath, nixpacksArgs...)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DOCKER_HOST=%s", dockerHost), fmt.Sprintf("PATH=%s", os.Getenv("PATH")))
	cmd.Stdout = streams.Out
	cmd.Stderr = streams.ErrOut
	cmd.Stdin = nil

	if err := cmd.Run(); err != nil {
		build.ImageBuildFinish()
		build.BuildFinish()

		return nil, "", err
	}
	build.ImageBuildFinish()
	build.BuildFinish()

	var imageID string
	if opts.ImageLabel != "" {
		built, err := docker.ImageInspect(ctx, opts.Tag)
		if err != nil {
			return nil, "", errors.Wrap(err, "could not inspect built image")
		}
		imageID = built.ID
	}

	build.PushStart()
	pushedImage, pushed, err := pushDeploymentImage(ctx, docker, streams, opts, imageID)
	if err != nil {
		build.PushFinish()

		return nil, "", err
	}
	build.PushFinish()

	img, err := findTaggedBuildImage(ctx, docker, dockerFactory.apiClient, opts, streams.ErrOut, pushed)
	if err == nil && pushedImage.Digest != "" {
		img.Tag = pushedImage.Tag
		img.Digest = pushedImage.Digest
	}

	return img, "", err
}
