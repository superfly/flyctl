package diag

import (
	"archive/zip"
	"bytes"
	"context"
	"io/fs"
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
	t.Setenv("HOME", "")
	require.NoError(t, os.Unsetenv("HOME"))
	configDir := t.TempDir()
	ctx := state.WithConfigDirectory(t.Context(), configDir)

	dir := filepath.Join(configDir, "agent-logs")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	log := "private key material\npassword example\n" +
		"srv <- (   55) \"set-token str 0123456789abcdef0123456789abcdef0123456789a\"\n" +
		"srv <- (   18) \"establish personal\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "1.log"), []byte(log), 0o600))

	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	require.NoError(t, fetchAgentLogs(ctx, z))
	require.NoError(t, z.Close())

	r, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	require.Len(t, r.File, 1)
	got, err := fs.ReadFile(r, "agent/1.log")
	require.NoError(t, err)

	require.Equal(t, "srv <- (   18) \"establish personal\"\n", string(got))
}
