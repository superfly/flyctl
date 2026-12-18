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
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func installTestArchive(t *testing.T, ctx context.Context, dir string, archive []byte, body io.Reader) error {
	t.Helper()
	t.Setenv("FLYCTL_INSTALL", filepath.Dir(dir))
	tag := "v1.2.3"
	name, err := releaseAssetName(tag, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	url := "https://github.com/superfly/flyctl/releases/download/" + tag + "/" + name
	sum := sha256.Sum256(archive)
	meta, err := json.Marshal(map[string]any{"tag_name": tag, "assets": []map[string]any{{
		"name": name, "size": len(archive), "digest": "sha256:" + hex.EncodeToString(sum[:]), "browser_download_url": url,
	}}})
	require.NoError(t, err)
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var r io.Reader = bytes.NewReader(meta)
		if req.URL.String() == url {
			r = body
		}

		return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(r)}, nil
	})}

	return installRelease(ctx, client, &Release{Version: tag, DownloadURL: url})
}

func TestFailedReleaseLeavesInstallationIntact(t *testing.T) {
	archive := []byte("invalid archive")
	for _, tc := range []struct {
		name string
		body io.Reader
		want string
	}{
		{"interrupted", io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF)), "unexpected EOF"},
		{"wrong digest", strings.NewReader("changed archive"), "checksum mismatch"},
		{"bad archive", bytes.NewReader(archive), "extracting flyctl release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "bin")
			require.NoError(t, os.Mkdir(dir, 0o755))
			name := "flyctl"
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			target := filepath.Join(dir, name)
			require.NoError(t, os.WriteFile(target, []byte("old"), 0o755))
			err := installTestArchive(t, t.Context(), dir, archive, tc.body)
			require.ErrorContains(t, err, tc.want)
			if tc.name == "interrupted" {
				assert.ErrorIs(t, err, ErrReleaseUnavailable)
			} else {
				assert.NotErrorIs(t, err, ErrReleaseUnavailable)
			}
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, "old", string(got))
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Len(t, files, 1)
		})
	}
}

func TestReleaseTransferTimeout(t *testing.T) {
	for _, scenario := range []string{"headers", "stalled", "progress", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if scenario == "headers" {
						<-req.Context().Done()

						return nil, req.Context().Err()
					}
					r, w := io.Pipe()
					go func() {
						defer w.Close()
						for range 3 {
							select {
							case <-req.Context().Done():
								_ = w.CloseWithError(req.Context().Err())

								return
							case <-time.After(20 * time.Second):
							}
							if _, err := w.Write([]byte("a")); err != nil {
								return
							}
							if scenario == "canceled" {
								cancel()
							}
							if scenario == "stalled" {
								<-req.Context().Done()
								_ = w.CloseWithError(req.Context().Err())

								return
							}
						}
					}()

					return &http.Response{StatusCode: http.StatusOK, Request: req, Body: r}, nil
				})}
				start := time.Now()
				n, err := copyRelease(ctx, client, "https://github.com/archive", "application/octet-stream", 3, secureReleaseURL, io.Discard)
				switch scenario {
				case "progress":
					require.NoError(t, err)
					assert.Equal(t, int64(3), n)
					assert.Equal(t, time.Minute, time.Since(start))
				case "canceled":
					require.ErrorIs(t, err, context.Canceled)
					assert.NotErrorIs(t, err, ErrReleaseUnavailable)
				default:
					require.ErrorIs(t, err, context.DeadlineExceeded)
					assert.ErrorIs(t, err, ErrReleaseUnavailable)
					want := 30 * time.Second
					if scenario == "stalled" {
						want += 20 * time.Second
					}
					assert.Equal(t, want, time.Since(start))
				}
			})
		})
	}
}

func TestDownloadVerifiedRelease(t *testing.T) {
	tag := "v1.2.3"
	assetName, err := releaseAssetName(tag, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	downloadURL := "https://github.com/superfly/flyctl/releases/download/" + tag + "/" + assetName
	archive := []byte("authenticated archive")
	digest := sha256.Sum256(archive)
	release := &Release{Version: tag, DownloadURL: downloadURL}

	metadata := func(digest string, size int64, url string) []byte {
		data, err := json.Marshal(map[string]any{
			"tag_name":   tag,
			"prerelease": false,
			"assets": []map[string]any{{
				"name":                 assetName,
				"digest":               digest,
				"browser_download_url": url,
				"size":                 size,
			}},
		})
		require.NoError(t, err)

		return data
	}

	client := func(metadata, archive []byte, archiveStatus int) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := metadata
			status := http.StatusOK
			if req.URL.String() == downloadURL {
				body = archive
				status = archiveStatus
			}

			return &http.Response{
				StatusCode: status,
				Status:     http.StatusText(status),
				Body:       io.NopCloser(bytes.NewReader(body)),
				Request:    req,
			}, nil
		})}
	}

	t.Run("accepts the selected GitHub asset", func(t *testing.T) {
		var got bytes.Buffer
		n, err := downloadVerifiedRelease(t.Context(), client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL),
			archive,
			http.StatusOK,
		), release, &got)
		require.NoError(t, err)
		assert.Equal(t, archive, got.Bytes())
		assert.Equal(t, int64(len(archive)), n)
	})

	t.Run("rejects changed archive bytes", func(t *testing.T) {
		_, err := downloadVerifiedRelease(t.Context(), client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL),
			[]byte("changed"),
			http.StatusOK,
		), release, io.Discard)
		assert.ErrorContains(t, err, "size mismatch")
		assert.NotErrorIs(t, err, ErrReleaseUnavailable)
	})

	t.Run("rejects a valid archive followed by extra bytes", func(t *testing.T) {
		_, err := downloadVerifiedRelease(t.Context(), client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL),
			append(archive, 0),
			http.StatusOK,
		), release, io.Discard)
		assert.ErrorContains(t, err, "response exceeds")
		assert.NotErrorIs(t, err, ErrReleaseUnavailable)
	})

	t.Run("rejects a changed digest", func(t *testing.T) {
		_, err := downloadVerifiedRelease(t.Context(), client(
			metadata("sha256:"+strings.Repeat("0", 64), int64(len(archive)), downloadURL),
			archive,
			http.StatusOK,
		), release, io.Discard)
		assert.ErrorContains(t, err, "checksum mismatch")
		assert.NotErrorIs(t, err, ErrReleaseUnavailable)
	})

	t.Run("rejects same-size changed archive bytes", func(t *testing.T) {
		changed := append([]byte(nil), archive...)
		changed[0] ^= 0xff
		_, err := downloadVerifiedRelease(t.Context(), client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL),
			changed,
			http.StatusOK,
		), release, io.Discard)
		assert.ErrorContains(t, err, "checksum mismatch")
	})

	t.Run("rejects a different asset URL", func(t *testing.T) {
		_, err := downloadVerifiedRelease(t.Context(), client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL+"-other"),
			archive,
			http.StatusOK,
		), release, io.Discard)
		assert.ErrorContains(t, err, "asset URL does not match")
		assert.NotErrorIs(t, err, ErrReleaseUnavailable)
	})

	t.Run("rejects a failed download", func(t *testing.T) {
		_, err := downloadVerifiedRelease(t.Context(), client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL),
			archive,
			http.StatusBadGateway,
		), release, io.Discard)
		assert.ErrorContains(t, err, "unexpected HTTP status Bad Gateway")
		assert.ErrorIs(t, err, ErrReleaseUnavailable)
	})

	t.Run("accepts a new HTTPS archive origin", func(t *testing.T) {
		redirected := client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL),
			archive,
			http.StatusOK,
		)
		base := redirected.Transport
		redirected.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := base.RoundTrip(req)
			if err == nil && req.URL.String() == downloadURL {
				final, parseErr := http.NewRequestWithContext(req.Context(), http.MethodGet, "https://example.com/archive", http.NoBody)
				require.NoError(t, parseErr)
				resp.Request = final
			}

			return resp, err
		})
		var got bytes.Buffer
		n, err := downloadVerifiedRelease(t.Context(), redirected, release, &got)
		require.NoError(t, err)
		assert.Equal(t, archive, got.Bytes())
		assert.Equal(t, int64(len(archive)), n)
	})

	t.Run("rejects metadata from another origin", func(t *testing.T) {
		redirected := client(
			metadata("sha256:"+hex.EncodeToString(digest[:]), int64(len(archive)), downloadURL),
			archive,
			http.StatusOK,
		)
		base := redirected.Transport
		redirected.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := base.RoundTrip(req)
			if err == nil && req.URL.String() != downloadURL {
				final, parseErr := http.NewRequestWithContext(req.Context(), http.MethodGet, "https://example.com/metadata", http.NoBody)
				require.NoError(t, parseErr)
				resp.Request = final
			}

			return resp, err
		})
		_, err := downloadVerifiedRelease(t.Context(), redirected, release, io.Discard)
		require.ErrorContains(t, err, "untrusted URL")
		assert.NotErrorIs(t, err, ErrReleaseUnavailable)
		assert.NotContains(t, err.Error(), "fly version upgrade")
		assert.NotContains(t, err.Error(), "fly.io/install")
	})

	t.Run("suggests retrying the verified upgrade when metadata is unavailable", func(t *testing.T) {
		blocked := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     http.StatusText(http.StatusForbidden),
				Body:       io.NopCloser(strings.NewReader("rate limited")),
				Request:    req,
			}, nil
		})}
		_, err := downloadVerifiedRelease(t.Context(), blocked, release, io.Discard)
		require.ErrorIs(t, err, ErrReleaseUnavailable)
		assert.ErrorContains(t, err, "fly version upgrade")
		assert.NotContains(t, err.Error(), "fly.io/install")
	})

	for _, tc := range []struct {
		name        string
		status      int
		err         error
		unavailable bool
	}{
		{"rate limited", http.StatusTooManyRequests, nil, true},
		{"missing tag", http.StatusNotFound, nil, false},
		{"malformed metadata", http.StatusOK, nil, false},
		{"DNS", 0, &net.DNSError{Err: "unreachable"}, true},
		{"timeout", 0, context.DeadlineExceeded, true},
		{"canceled", 0, context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				deadline, ok := req.Context().Deadline()
				require.True(t, ok)
				assert.WithinDuration(t, time.Now().Add(5*time.Second), deadline, time.Second)
				if tc.err != nil {
					return nil, tc.err
				}

				return &http.Response{Request: req, StatusCode: tc.status, Body: http.NoBody}, nil
			})}
			_, err := downloadVerifiedRelease(t.Context(), client, release, io.Discard)
			require.Error(t, err)
			if tc.unavailable {
				assert.ErrorIs(t, err, ErrReleaseUnavailable)
			} else {
				assert.NotErrorIs(t, err, ErrReleaseUnavailable)
			}
		})
	}
}

func TestValidateReleaseDownloadURL(t *testing.T) {
	assetName, err := releaseAssetName("v1.2.3", runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	valid := "https://github.com/superfly/flyctl/releases/download/v1.2.3/" + assetName

	for _, tc := range []struct {
		name string
		url  string
		want string
	}{
		{"other origin", "https://example.com/superfly/flyctl/releases/download/v1.2.3/" + assetName, "untrusted"},
		{"other repository", "https://github.com/attacker/flyctl/releases/download/v1.2.3/" + assetName, "untrusted"},
		{"other version", strings.Replace(valid, "v1.2.3/", "v1.2.4/", 1), "selected version"},
		{"other platform", strings.TrimSuffix(valid, assetName) + "flyctl_1.2.3_Linux_386.tar.gz", "want"},
		{"query", valid + "?download=1", "untrusted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := validateReleaseDownloadURL(&Release{Version: "v1.2.3", DownloadURL: tc.url})
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestReleaseAssetName(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch, want string
	}{
		{"darwin", "arm64", "flyctl_1.2.3_macOS_arm64.tar.gz"},
		{"darwin", "amd64", "flyctl_1.2.3_macOS_x86_64.tar.gz"},
		{"linux", "arm64", "flyctl_1.2.3_Linux_arm64.tar.gz"},
		{"linux", "amd64", "flyctl_1.2.3_Linux_x86_64.tar.gz"},
		{"windows", "arm64", "flyctl_1.2.3_Windows_arm64.zip"},
		{"windows", "amd64", "flyctl_1.2.3_Windows_x86_64.zip"},
	} {
		got, err := releaseAssetName("v1.2.3", tc.goos, tc.goarch)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
	_, err := releaseAssetName("v1.2.3", "linux", "386")
	assert.ErrorContains(t, err, "not supported")
}

func TestReleaseArchiveExtraction(t *testing.T) {
	t.Run("tar extracts only a regular flyctl", func(t *testing.T) {
		archive := tarGzipArchive(t, &tar.Header{Name: "flyctl", Mode: 0o755, Size: 6, Typeflag: tar.TypeReg}, []byte("binary"))
		stage := t.TempDir()
		require.NoError(t, extractTarGzipFile(t.Context(), bytes.NewReader(archive), stage, "flyctl"))
		got, err := os.ReadFile(filepath.Join(stage, "flyctl"))
		require.NoError(t, err)
		assert.Equal(t, []byte("binary"), got)
	})

	t.Run("tar checks the gzip trailer after writing the binary", func(t *testing.T) {
		archive := tarGzipArchive(t, &tar.Header{Name: "flyctl", Size: 6, Typeflag: tar.TypeReg}, []byte("binary"))
		archive[len(archive)-8] ^= 1
		err := extractTarGzipFile(t.Context(), bytes.NewReader(archive), t.TempDir(), "flyctl")
		assert.ErrorIs(t, err, gzip.ErrChecksum)
	})

	t.Run("tar rejects a flyctl symlink", func(t *testing.T) {
		archive := tarGzipArchive(t, &tar.Header{Name: "flyctl", Linkname: "/tmp/evil", Typeflag: tar.TypeSymlink}, nil)
		err := extractTarGzipFile(t.Context(), bytes.NewReader(archive), t.TempDir(), "flyctl")
		assert.ErrorContains(t, err, "invalid flyctl")
	})

	t.Run("zip checks the checksum after reading the declared size", func(t *testing.T) {
		var archive bytes.Buffer
		zw := zip.NewWriter(&archive)
		f, err := zw.CreateHeader(&zip.FileHeader{Name: "flyctl.exe", Method: zip.Store})
		require.NoError(t, err)
		_, err = f.Write([]byte("binary"))
		require.NoError(t, err)
		require.NoError(t, zw.Close())

		corrupted := bytes.Replace(archive.Bytes(), []byte("binary"), []byte("BinAry"), 1)
		err = extractZipFiles(t.Context(), io.NewSectionReader(bytes.NewReader(corrupted), 0, int64(len(corrupted))), t.TempDir(), "flyctl.exe")
		assert.ErrorIs(t, err, zip.ErrChecksum)
	})

	t.Run("zip requires both Windows files", func(t *testing.T) {
		var archive bytes.Buffer
		zw := zip.NewWriter(&archive)
		f, err := zw.Create("flyctl.exe")
		require.NoError(t, err)
		_, err = f.Write([]byte("binary"))
		require.NoError(t, err)
		require.NoError(t, zw.Close())

		err = extractZipFiles(t.Context(), io.NewSectionReader(bytes.NewReader(archive.Bytes()), 0, int64(archive.Len())), t.TempDir(), "flyctl.exe", "wintun.dll")
		assert.ErrorContains(t, err, "does not contain wintun.dll")
	})
}

func tarGzipArchive(t *testing.T, header *tar.Header, data []byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(header))
	if data != nil {
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	return archive.Bytes()
}

func TestSecureReleaseURL(t *testing.T) {
	for rawURL, want := range map[string]bool{
		"https://api.github.com/repos/superfly/flyctl/releases/tags/v1": true,
		"https://github.com/superfly/flyctl/releases/download/v1/a":     true,
		"https://release-assets.githubusercontent.com/a":                true,
		"https://example.com/a":                                         true,
		"http://github.com/a":                                           false,
		"https://user@example.com/a":                                    false,
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, http.NoBody)
		require.NoError(t, err)
		assert.Equal(t, want, secureReleaseURL(req.URL), rawURL)
	}
}

func TestReleaseHTTPClientRejectsInsecureRedirect(t *testing.T) {
	client := newReleaseHTTPClient()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/release", http.NoBody)
	require.NoError(t, err)
	err = client.CheckRedirect(req, []*http.Request{{URL: req.URL}})
	assert.ErrorContains(t, err, "insecure URL")
}
