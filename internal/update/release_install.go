package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ErrReleaseUnavailable marks a failed transfer, never a verification or install error.
var ErrReleaseUnavailable = errors.New("GitHub release unavailable")

const (
	maxReleaseMetadataSize = 1 << 20
	maxReleaseArchiveSize  = 128 << 20
	maxReleaseFileSize     = 256 << 20
)

type githubRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		Digest             string `json:"digest"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Size               int64  `json:"size"`
	} `json:"assets"`
}

// Keep the verified archive open and stage files on the installation filesystem.
func installRelease(ctx context.Context, client *http.Client, release *Release) error {
	root, err := flyctlInstallDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(root, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".flyctl-upgrade-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	archive, err := os.CreateTemp(stage, "archive-*")
	if err != nil {
		return err
	}
	defer archive.Close()

	size, err := downloadVerifiedRelease(ctx, client, release, archive)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	return installReleaseArchive(ctx, dir, stage, io.NewSectionReader(archive, 0, size))
}

func newReleaseHTTPClient() *http.Client {
	return &http.Client{
		Transport: http.DefaultTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many release download redirects")
			}
			if !secureReleaseURL(req.URL) {
				return fmt.Errorf("release download redirected to insecure URL %q", req.URL.Redacted())
			}

			return nil
		},
	}
}

func downloadVerifiedRelease(ctx context.Context, client *http.Client, release *Release, dst io.Writer) (int64, error) {
	tag, assetName, err := validateReleaseDownloadURL(release)
	if err != nil {
		return 0, err
	}

	metadataURL := "https://api.github.com/repos/superfly/flyctl/releases/tags/" + url.PathEscape(tag)
	metadataCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	var metadata bytes.Buffer
	_, err = copyRelease(metadataCtx, client, metadataURL, "application/vnd.github+json", maxReleaseMetadataSize, githubMetadataURL, &metadata)
	cancel()
	if err != nil {
		return 0, fmt.Errorf("reading GitHub release metadata: %w; upgrade manually with %s", err, manualUpgradeCommand())
	}

	var github githubRelease
	if err := json.Unmarshal(metadata.Bytes(), &github); err != nil {
		return 0, fmt.Errorf("decoding GitHub release metadata: %w", err)
	}
	if github.TagName != tag {
		return 0, errors.New("GitHub release metadata does not match the selected flyctl release")
	}

	var expectedDigest string
	var expectedSize int64
	for _, asset := range github.Assets {
		if asset.Name != assetName {
			continue
		}
		if asset.BrowserDownloadURL != release.DownloadURL {
			return 0, errors.New("GitHub release asset URL does not match the selected flyctl release")
		}
		expectedDigest = asset.Digest
		expectedSize = asset.Size

		break
	}
	if expectedDigest == "" {
		return 0, fmt.Errorf("GitHub release %s has no digest for %s", tag, assetName)
	}
	if expectedSize < 1 || expectedSize > maxReleaseArchiveSize {
		return 0, fmt.Errorf("invalid GitHub release asset size %d", expectedSize)
	}

	wantDigest, err := parseSHA256Digest(expectedDigest)
	if err != nil {
		return 0, fmt.Errorf("invalid GitHub release asset digest: %w", err)
	}
	h := sha256.New()
	n, err := copyRelease(ctx, client, release.DownloadURL, "application/octet-stream", expectedSize, secureReleaseURL, io.MultiWriter(dst, h))
	if err != nil {
		return 0, fmt.Errorf("downloading flyctl release: %w", err)
	}
	if n != expectedSize {
		return 0, fmt.Errorf("flyctl release size mismatch: got %d, want %d", n, expectedSize)
	}
	if !bytes.Equal(h.Sum(nil), wantDigest) {
		return 0, errors.New("flyctl release checksum mismatch")
	}

	return n, nil
}

func validateReleaseDownloadURL(release *Release) (string, string, error) {
	if release == nil {
		return "", "", errors.New("missing flyctl release metadata")
	}
	u, err := url.Parse(release.DownloadURL)
	if err != nil {
		return "", "", fmt.Errorf("invalid flyctl release URL: %w", err)
	}
	parts := strings.Split(u.Path, "/")
	if u.Scheme != "https" || u.Hostname() != "github.com" || u.Port() != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(parts) != 7 || parts[1] != "superfly" || parts[2] != "flyctl" || parts[3] != "releases" || parts[4] != "download" {
		return "", "", fmt.Errorf("untrusted flyctl release URL %q", u.Redacted())
	}

	tag := release.Version
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	assetName := path.Base(u.Path)
	if parts[5] != tag || parts[6] != assetName || assetName == "." || assetName == "" {
		return "", "", errors.New("flyctl release URL does not match the selected version")
	}
	expectedAsset, err := releaseAssetName(tag, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", "", err
	}
	if assetName != expectedAsset {
		return "", "", fmt.Errorf("flyctl release URL selects %q, want %q for this platform", assetName, expectedAsset)
	}

	return tag, assetName, nil
}

func releaseAssetName(tag, goos, goarch string) (string, error) {
	version := strings.TrimPrefix(tag, "v")
	var osName, extension string
	switch goos {
	case "darwin":
		osName, extension = "macOS", ".tar.gz"
	case "linux":
		osName, extension = "Linux", ".tar.gz"
	case "windows":
		osName, extension = "Windows", ".zip"
	default:
		return "", fmt.Errorf("automatic flyctl upgrades are not supported on %s/%s", goos, goarch)
	}
	archName := goarch
	if goarch == "amd64" {
		archName = "x86_64"
	}
	if archName != "x86_64" && archName != "arm64" {
		return "", fmt.Errorf("automatic flyctl upgrades are not supported on %s/%s", goos, goarch)
	}

	return fmt.Sprintf("flyctl_%s_%s_%s%s", version, osName, archName, extension), nil
}

func secureReleaseURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.User == nil
}

func githubMetadataURL(u *url.URL) bool {
	return secureReleaseURL(u) && u.Hostname() == "api.github.com" && u.Port() == ""
}

func copyRelease(ctx context.Context, client *http.Client, rawURL, accept string, limit int64, allowedFinalURL func(*url.URL) bool, dst io.Writer) (int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(releaseIdleTimeout, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "flyctl")

	resp, err := client.Do(req)
	if err != nil {
		return 0, releaseTransferError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.Request == nil || !allowedFinalURL(resp.Request.URL) {
		return 0, errors.New("release response came from an untrusted URL")
	}
	if code := resp.StatusCode; code != http.StatusOK {
		err := fmt.Errorf("unexpected HTTP status %s", resp.Status)
		if code == http.StatusForbidden || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code/100 == 5 {
			return 0, fmt.Errorf("%w: %w", ErrReleaseUnavailable, err)
		}

		return 0, err
	}

	n, err := io.Copy(dst, io.LimitReader(progressReader{resp.Body, timer}, limit+1))
	if err != nil {
		return 0, releaseTransferError(ctx, err)
	}
	if err := context.Cause(ctx); err != nil {
		return 0, releaseTransferError(ctx, err)
	}
	if n > limit {
		return 0, fmt.Errorf("response exceeds %d bytes", limit)
	}

	return n, nil
}

// Cover both waiting for headers and a stalled response body. A slow transfer
// can continue while it makes progress.
const releaseIdleTimeout = 30 * time.Second

type progressReader struct {
	io.Reader
	timer *time.Timer
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(releaseIdleTimeout)
	}

	return n, err
}

func releaseTransferError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		err = context.Cause(ctx)
	}

	var op *net.OpError
	var dns *net.DNSError
	var network net.Error
	if errors.As(err, &op) || errors.As(err, &dns) || (errors.As(err, &network) && network.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", ErrReleaseUnavailable, err)
	}

	return err
}

func stageReleaseFile(ctx context.Context, target string, data io.Reader, size int64) (err error) {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}()

	// Read through EOF for ZIP checksum verification. The caller has already
	// checked the declared size against the file limit.
	n, err := io.Copy(f, io.LimitReader(cancelReader{ctx, data}, size+1))
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("release file size mismatch: got %d, want %d", n, size)
	}
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o755); err != nil {
			return err
		}
	}

	return f.Sync()
}

type cancelReader struct {
	ctx context.Context
	io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}

	return r.Reader.Read(p)
}

func manualUpgradeCommand() string {
	if runtime.GOOS == "windows" {
		return `iwr https://fly.io/install.ps1 -useb | iex`
	}

	return `curl -L "https://fly.io/install.sh" | sh`
}

func parseSHA256Digest(digest string) ([]byte, error) {
	algorithm, encoded, ok := strings.Cut(digest, ":")
	if !ok || algorithm != "sha256" || len(encoded) != sha256.Size*2 {
		return nil, errors.New("expected a sha256 digest")
	}
	decoded, err := hex.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("expected a hexadecimal sha256 digest")
	}

	return decoded, nil
}

func extractTarGzipFile(ctx context.Context, archive io.Reader, stage, filename string) error {
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(cancelReader{ctx, gz})
	found := false
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if header.Name != filename && header.Name != "./"+filename {
			continue
		}
		if found {
			return fmt.Errorf("release archive contains more than one %s", filename)
		}
		if header.Typeflag != tar.TypeReg || header.Size < 1 || header.Size > maxReleaseFileSize {
			return fmt.Errorf("release archive contains an invalid %s", filename)
		}
		if err := stageReleaseFile(ctx, filepath.Join(stage, filename), tr, header.Size); err != nil {
			return err
		}
		found = true
	}
	if !found {
		return fmt.Errorf("release archive does not contain %s", filename)
	}

	// tar can finish before gzip validates its trailer.
	_, err = io.Copy(io.Discard, cancelReader{ctx, gz})

	return err
}

func extractZipFiles(ctx context.Context, archive *io.SectionReader, stage string, filenames ...string) error {
	zr, err := zip.NewReader(archive, archive.Size())
	if err != nil {
		return err
	}
	for _, filename := range filenames {
		found := false
		for _, file := range zr.File {
			if file.Name != filename {
				continue
			}
			if found {
				return fmt.Errorf("release archive contains more than one %s", filename)
			}
			if !file.Mode().IsRegular() || file.UncompressedSize64 < 1 || file.UncompressedSize64 > maxReleaseFileSize {
				return fmt.Errorf("release archive contains an invalid %s", filename)
			}
			reader, err := file.Open()
			if err != nil {
				return err
			}
			writeErr := stageReleaseFile(ctx, filepath.Join(stage, filename), reader, int64(file.UncompressedSize64))
			closeErr := reader.Close()
			if writeErr != nil {
				return writeErr
			}
			if closeErr != nil {
				return closeErr
			}
			found = true
		}
		if !found {
			return fmt.Errorf("release archive does not contain %s", filename)
		}
	}

	return nil
}
