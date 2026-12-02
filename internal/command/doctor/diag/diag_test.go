package diag

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunReportsRejectedUpload(t *testing.T) {
	status := http.StatusForbidden
	uploads := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPut, r.Method)
		uploads++
		w.WriteHeader(status)
	}))
	defer srv.Close()

	// The upload uses the default client, which doesn't trust the test server.
	transport := http.DefaultClient.Transport
	http.DefaultClient.Transport = srv.Client().Transport
	defer func() { http.DefaultClient.Transport = transport }()

	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Bool("force", true, "")
	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = flag.NewContext(ctx, flags)
	ctx = state.WithConfigDirectory(ctx, t.TempDir())
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		CreateDoctorUrlFunc: func(context.Context) (string, error) {
			return srv.URL + "/123/abc-1.zip", nil
		},
	})

	require.ErrorContains(t, Run(ctx), "403")

	status = http.StatusOK
	require.NoError(t, Run(ctx))
	require.Equal(t, 2, uploads)
}

func TestFetchAgentLogsDropsTokens(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dir := filepath.Join(home, ".fly", "agent-logs")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	log := "srv <- (   55) \"set-token str 0123456789abcdef0123456789abcdef0123456789a\"\n" +
		"srv <- (   18) \"establish personal\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "1.log"), []byte(log), 0o600))

	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	require.NoError(t, fetchAgentLogs(t.Context(), z))
	require.NoError(t, z.Close())

	r, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	require.Len(t, r.File, 1)
	f, err := r.File[0].Open()
	require.NoError(t, err)
	got, err := io.ReadAll(f)
	require.NoError(t, err)

	require.Equal(t, "srv <- (   18) \"establish personal\"\n", string(got))
}
