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

func downloadVerifiedRelease(ctx context.Context, release *Release) ([]byte, string, error) {
	return downloadVerifiedReleaseWithClient(ctx, newReleaseHTTPClient(), release)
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

func downloadVerifiedReleaseWithClient(ctx context.Context, client *http.Client, release *Release) ([]byte, string, error) {
	tag, assetName, err := validateReleaseDownloadURL(release)
	if err != nil {
		return nil, "", err
	}

	metadataURL := "https://api.github.com/repos/superfly/flyctl/releases/tags/" + url.PathEscape(tag)
	metadataCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	metadata, err := getReleaseBytes(metadataCtx, client, metadataURL, "application/vnd.github+json", maxReleaseMetadataSize, githubMetadataURL)
	cancel()
	if err != nil {
		return nil, "", fmt.Errorf("reading GitHub release metadata: %w; upgrade manually with %s", err, manualUpgradeCommand())
	}

	var github githubRelease
	if err := json.Unmarshal(metadata, &github); err != nil {
		return nil, "", fmt.Errorf("decoding GitHub release metadata: %w", err)
	}
	if github.TagName != tag {
		return nil, "", errors.New("GitHub release metadata does not match the selected flyctl release")
	}

	var expectedDigest string
	var expectedSize int64
	for _, asset := range github.Assets {
		if asset.Name != assetName {
			continue
		}
		if asset.BrowserDownloadURL != release.DownloadURL {
			return nil, "", errors.New("GitHub release asset URL does not match the selected flyctl release")
		}
		expectedDigest = asset.Digest
		expectedSize = asset.Size

		break
	}
	if expectedDigest == "" {
		return nil, "", fmt.Errorf("GitHub release %s has no digest for %s", tag, assetName)
	}
	if expectedSize < 1 || expectedSize > maxReleaseArchiveSize {
		return nil, "", fmt.Errorf("invalid GitHub release asset size %d", expectedSize)
	}

	wantDigest, err := parseSHA256Digest(expectedDigest)
	if err != nil {
		return nil, "", fmt.Errorf("invalid GitHub release asset digest: %w", err)
	}
	archive, err := getReleaseBytes(ctx, client, release.DownloadURL, "application/octet-stream", expectedSize, secureReleaseURL)
	if err != nil {
		return nil, "", fmt.Errorf("downloading flyctl release: %w", err)
	}
	if int64(len(archive)) != expectedSize {
		return nil, "", fmt.Errorf("flyctl release size mismatch: got %d, want %d", len(archive), expectedSize)
	}
	gotDigest := sha256.Sum256(archive)
	if !bytes.Equal(gotDigest[:], wantDigest) {
		return nil, "", errors.New("flyctl release checksum mismatch")
	}

	return archive, assetName, nil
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

func getReleaseBytes(ctx context.Context, client *http.Client, rawURL, accept string, limit int64, allowedFinalURL func(*url.URL) bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "flyctl")

	resp, err := client.Do(req)
	if err != nil {
		return nil, releaseTransferError(err)
	}
	defer resp.Body.Close()
	if resp.Request == nil || !allowedFinalURL(resp.Request.URL) {
		return nil, errors.New("release response came from an untrusted URL")
	}
	if code := resp.StatusCode; code != http.StatusOK {
		err := fmt.Errorf("unexpected HTTP status %s", resp.Status)
		if code == http.StatusForbidden || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code/100 == 5 {
			return nil, fmt.Errorf("%w: %w", ErrReleaseUnavailable, err)
		}

		return nil, err
	}

	data, err := readReleaseBytes(resp.Body, limit)
	if err != nil {
		return nil, releaseTransferError(err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}

	return data, nil
}

// Callers cap the size before allocating. Leave room for one excess byte and
// the final read through EOF (including the ZIP checksum) without growing.
func readReleaseBytes(r io.Reader, limit int64) ([]byte, error) {
	buf := bytes.NewBuffer(make([]byte, 0, limit+1+bytes.MinRead))
	_, err := buf.ReadFrom(io.LimitReader(r, limit+1))

	return buf.Bytes(), err
}

func releaseTransferError(err error) error {
	var op *net.OpError
	var dns *net.DNSError
	var network net.Error
	if errors.As(err, &op) || errors.As(err, &dns) || (errors.As(err, &network) && network.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", ErrReleaseUnavailable, err)
	}

	return err
}

func writeUpgradeTemp(dir, name string, data io.Reader) (string, error) {
	f, err := os.CreateTemp(dir, "."+name+"-upgrade-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = io.Copy(f, data); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" {
		if err = f.Chmod(0o755); err != nil {
			return "", err
		}
	}
	if err = f.Close(); err != nil {
		return "", err
	}

	return f.Name(), nil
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

func extractTarGzipFile(archive []byte, filename string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var data []byte
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Name != filename && header.Name != "./"+filename {
			continue
		}
		if data != nil {
			return nil, fmt.Errorf("release archive contains more than one %s", filename)
		}
		if header.Typeflag != tar.TypeReg || header.Size < 1 || header.Size > maxReleaseFileSize {
			return nil, fmt.Errorf("release archive contains an invalid %s", filename)
		}
		data, err = readReleaseBytes(tr, header.Size)
		if err != nil {
			return nil, err
		}
		if int64(len(data)) != header.Size {
			return nil, fmt.Errorf("release archive contains a truncated %s", filename)
		}
	}
	if data == nil {
		return nil, fmt.Errorf("release archive does not contain %s", filename)
	}

	return data, nil
}

func extractZipFiles(archive []byte, filenames ...string) (map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]bool, len(filenames))
	for _, filename := range filenames {
		wanted[filename] = true
	}
	extracted := make(map[string][]byte, len(filenames))
	for _, file := range zr.File {
		if !wanted[file.Name] {
			continue
		}
		if _, ok := extracted[file.Name]; ok {
			return nil, fmt.Errorf("release archive contains more than one %s", file.Name)
		}
		if !file.Mode().IsRegular() || file.UncompressedSize64 < 1 || file.UncompressedSize64 > maxReleaseFileSize {
			return nil, fmt.Errorf("release archive contains an invalid %s", file.Name)
		}
		reader, err := file.Open()
		if err != nil {
			return nil, err
		}
		data, readErr := readReleaseBytes(reader, int64(file.UncompressedSize64))
		closeErr := reader.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if uint64(len(data)) != file.UncompressedSize64 {
			return nil, fmt.Errorf("release archive contains a truncated %s", file.Name)
		}
		extracted[file.Name] = data
	}
	for _, filename := range filenames {
		if extracted[filename] == nil {
			return nil, fmt.Errorf("release archive does not contain %s", filename)
		}
	}

	return extracted, nil
}
