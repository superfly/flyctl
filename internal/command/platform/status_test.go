package platform

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

func TestStatusJSONReportsUndecodableBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("<html>maintenance</html>"))
	}))
	t.Cleanup(srv.Close)

	orig := statusAPIURL
	statusAPIURL = srv.URL + "/"
	t.Cleanup(func() { statusAPIURL = orig })

	cmd := newStatus()
	require.NoError(t, cmd.ParseFlags(nil))
	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})

	require.ErrorContains(t, runStatus(ctx), "failed to decode status")
	require.Empty(t, out.String())
}
