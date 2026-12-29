package imgsrc

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestInstallNixpacksReleaseVerifiesAndInstallsExecutable(t *testing.T) {
	archive := nixpacksTestArchive(t, []byte("verified binary"))
	sum := sha256.Sum256(archive)
	release := nixpacksRelease{asset: "nixpacks-test.tar.gz", sha256: hex.EncodeToString(sum[:])}
	originalClient := nixpacksHTTPClient
	nixpacksHTTPClient = nixpacksTestClient(http.StatusOK, archive)
	t.Cleanup(func() { nixpacksHTTPClient = originalClient })
	binDir := t.TempDir()

	if err := installNixpacksRelease(context.Background(), binDir, release); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(binDir, "nixpacks"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "verified binary" {
		t.Fatalf("installed data = %q, want verified binary", data)
	}
	info, err := os.Stat(filepath.Join(binDir, "nixpacks"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("installed mode = %04o, want 0700", info.Mode().Perm())
	}
}

func TestInstallNixpacksReleaseRejectsUnverifiedArchive(t *testing.T) {
	archive := nixpacksTestArchive(t, []byte("unverified binary"))
	originalClient := nixpacksHTTPClient
	nixpacksHTTPClient = nixpacksTestClient(http.StatusOK, archive)
	t.Cleanup(func() { nixpacksHTTPClient = originalClient })
	binDir := t.TempDir()
	destination := filepath.Join(binDir, "nixpacks")
	if err := os.WriteFile(destination, []byte("existing binary"), 0o700); err != nil {
		t.Fatal(err)
	}

	err := installNixpacksRelease(context.Background(), binDir, nixpacksRelease{asset: "nixpacks-test.tar.gz", sha256: "wrong"})
	if err == nil {
		t.Fatal("unverified archive installed")
	}
	data, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "existing binary" {
		t.Fatalf("existing binary replaced with %q", data)
	}
}

func TestInstallNixpacksReleaseRequiresSuccessfulResponse(t *testing.T) {
	originalClient := nixpacksHTTPClient
	nixpacksHTTPClient = nixpacksTestClient(http.StatusNotFound, []byte("not found"))
	t.Cleanup(func() { nixpacksHTTPClient = originalClient })

	if err := installNixpacksRelease(context.Background(), t.TempDir(), nixpacksRelease{asset: "missing.tar.gz"}); err == nil {
		t.Fatal("unsuccessful response accepted")
	}
}

func TestInstallNixpacksReleaseRejectsUnexpectedOrigin(t *testing.T) {
	archive := nixpacksTestArchive(t, []byte("binary"))
	sum := sha256.Sum256(archive)
	originalClient := nixpacksHTTPClient
	nixpacksHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		finalRequest := req.Clone(req.Context())
		finalRequest.URL.Scheme = "https"
		finalRequest.URL.Host = "example.com"

		return &http.Response{
			StatusCode:    http.StatusOK,
			Status:        http.StatusText(http.StatusOK),
			Body:          io.NopCloser(bytes.NewReader(archive)),
			ContentLength: int64(len(archive)),
			Request:       finalRequest,
		}, nil
	})}
	t.Cleanup(func() { nixpacksHTTPClient = originalClient })

	err := installNixpacksRelease(context.Background(), t.TempDir(), nixpacksRelease{asset: "nixpacks-test.tar.gz", sha256: hex.EncodeToString(sum[:])})
	if err == nil {
		t.Fatal("unexpected release origin accepted")
	}
}

func TestInstallNixpacksReleaseRejectsOversizedResponse(t *testing.T) {
	originalClient := nixpacksHTTPClient
	nixpacksHTTPClient = nixpacksTestClient(http.StatusOK, make([]byte, maxNixpacksArchiveSize+1))
	t.Cleanup(func() { nixpacksHTTPClient = originalClient })

	if err := installNixpacksRelease(context.Background(), t.TempDir(), nixpacksRelease{asset: "large.tar.gz"}); err == nil {
		t.Fatal("oversized release archive accepted")
	}
}

func TestInstallNixpacksReleaseRejectsInvalidArchiveWithoutReplacingBinary(t *testing.T) {
	archive := nixpacksTestArchiveEntry(t, "nixpacks", tar.TypeSymlink, []byte("target"))
	sum := sha256.Sum256(archive)
	originalClient := nixpacksHTTPClient
	nixpacksHTTPClient = nixpacksTestClient(http.StatusOK, archive)
	t.Cleanup(func() { nixpacksHTTPClient = originalClient })
	binDir := t.TempDir()
	destination := filepath.Join(binDir, "nixpacks")
	if err := os.WriteFile(destination, []byte("existing binary"), 0o700); err != nil {
		t.Fatal(err)
	}

	err := installNixpacksRelease(context.Background(), binDir, nixpacksRelease{asset: "nixpacks-test.tar.gz", sha256: hex.EncodeToString(sum[:])})
	if err == nil {
		t.Fatal("archive with non-regular executable installed")
	}
	data, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "existing binary" {
		t.Fatalf("existing binary replaced with %q", data)
	}
}

func TestInstallNixpacksReleaseCancellationPreservesBinary(t *testing.T) {
	originalClient := nixpacksHTTPClient
	nixpacksHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()

		return nil, req.Context().Err()
	})}
	t.Cleanup(func() { nixpacksHTTPClient = originalClient })
	binDir := t.TempDir()
	destination := filepath.Join(binDir, "nixpacks")
	if err := os.WriteFile(destination, []byte("existing binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := installNixpacksRelease(ctx, binDir, nixpacksRelease{asset: "nixpacks-test.tar.gz"}); err == nil {
		t.Fatal("canceled download succeeded")
	}
	data, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "existing binary" {
		t.Fatalf("existing binary replaced with %q", data)
	}
}

func TestCheckNixpacksRedirect(t *testing.T) {
	for _, rawURL := range []string{
		"https://github.com/railwayapp/nixpacks/releases/download/v1.41.0/nixpacks.tar.gz",
		"https://release-assets.githubusercontent.com/github-production-release-asset/nixpacks.tar.gz",
	} {
		t.Run(rawURL, func(t *testing.T) {
			parsed, err := url.Parse(rawURL)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkNixpacksRedirect(&http.Request{URL: parsed}, nil); err != nil {
				t.Fatalf("allowed redirect rejected: %v", err)
			}
		})
	}

	for _, rawURL := range []string{
		"http://github.com/railwayapp/nixpacks/releases/download/v1.41.0/nixpacks.tar.gz",
		"https://example.com/nixpacks.tar.gz",
	} {
		t.Run(rawURL, func(t *testing.T) {
			parsed, err := url.Parse(rawURL)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkNixpacksRedirect(&http.Request{URL: parsed}, nil); err == nil {
				t.Fatal("unsafe redirect accepted")
			}
		})
	}
}

func nixpacksTestClient(status int, body []byte) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		finalRequest := req.Clone(req.Context())
		finalRequest.URL.Scheme = "https"
		finalRequest.URL.Host = "release-assets.githubusercontent.com"

		return &http.Response{
			StatusCode:    status,
			Status:        http.StatusText(status),
			Body:          io.NopCloser(bytes.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       finalRequest,
		}, nil
	})}
}

func nixpacksTestArchive(t *testing.T, executable []byte) []byte {
	return nixpacksTestArchiveEntry(t, "nixpacks", tar.TypeReg, executable)
}

func nixpacksTestArchiveEntry(t *testing.T, name string, typeflag byte, contents []byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	header := &tar.Header{Name: name, Mode: 0o755, Typeflag: typeflag}
	if typeflag == tar.TypeReg {
		header.Size = int64(len(contents))
	} else {
		header.Linkname = strings.TrimSpace(string(contents))
	}
	if err := tarWriter.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if typeflag == tar.TypeReg {
		if _, err := tarWriter.Write(contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}

	return archive.Bytes()
}
