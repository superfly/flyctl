package certificates

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestCertificatesListAllPages(t *testing.T) {
	// Three pages: "" -> "p2" -> "p3" -> end.
	pages := map[string]*fly.ListCertificatesResponse{
		"":   {Certificates: []fly.CertificateSummary{{Hostname: "a.example.com"}}, NextCursor: "p2", TotalCount: 3},
		"p2": {Certificates: []fly.CertificateSummary{{Hostname: "b.example.com"}}, NextCursor: "p3", TotalCount: 3},
		"p3": {Certificates: []fly.CertificateSummary{{Hostname: "c.example.com"}}, TotalCount: 3},
	}
	want := []string{"a.example.com", "b.example.com", "c.example.com"}

	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", jsonOutput), func(t *testing.T) {
			var cursors []string
			io, _, out, errOut := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), io)
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOutput})
			ctx = appconfig.WithName(ctx, "test-app")
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListCertificatesFunc: func(_ context.Context, _ string, opts *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error) {
					cursors = append(cursors, opts.Cursor)
					resp, ok := pages[opts.Cursor]
					if !ok {
						return nil, fmt.Errorf("unexpected cursor %q", opts.Cursor)
					}

					return resp, nil
				},
			})

			require.NoError(t, runCertificatesList(ctx))
			require.Equal(t, []string{"", "p2", "p3"}, cursors)
			require.NotContains(t, out.String()+errOut.String(), "Showing")

			if jsonOutput {
				var got []fly.CertificateSummary
				require.NoError(t, json.Unmarshal(out.Bytes(), &got), "stdout: %s", out)
				hostnames := make([]string, 0, len(got))
				for _, c := range got {
					hostnames = append(hostnames, c.Hostname)
				}
				require.Equal(t, want, hostnames)
			} else {
				for _, h := range want {
					require.Contains(t, out.String(), h)
				}
			}
		})
	}
}

func TestCertificatesListEmptyJSON(t *testing.T) {
	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = appconfig.WithName(ctx, "test-app")
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListCertificatesFunc: func(context.Context, string, *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error) {
			return &fly.ListCertificatesResponse{Certificates: []fly.CertificateSummary{}}, nil
		},
	})

	require.NoError(t, runCertificatesList(ctx))
	require.Equal(t, "[]", strings.TrimSpace(out.String()))
}

func TestCertificatesListPageError(t *testing.T) {
	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = appconfig.WithName(ctx, "test-app")
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListCertificatesFunc: func(_ context.Context, _ string, opts *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error) {
			if opts.Cursor == "" {
				return &fly.ListCertificatesResponse{
					Certificates: []fly.CertificateSummary{{Hostname: "a.example.com"}},
					NextCursor:   "p2",
					TotalCount:   2,
				}, nil
			}

			return nil, fmt.Errorf("page %q failed", opts.Cursor)
		},
	})

	// A failed later page fails the command instead of printing a partial list.
	require.ErrorContains(t, runCertificatesList(ctx), `page "p2" failed`)
	require.Empty(t, out.String())
}

func TestCertificatesListStalledCursor(t *testing.T) {
	for name, page := range map[string]func(cursor string) *fly.ListCertificatesResponse{
		"same cursor": func(string) *fly.ListCertificatesResponse {
			return &fly.ListCertificatesResponse{Certificates: []fly.CertificateSummary{{Hostname: "a.example.com"}}, NextCursor: "p2"}
		},
		"empty page": func(cursor string) *fly.ListCertificatesResponse {
			return &fly.ListCertificatesResponse{NextCursor: cursor + "x"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			io, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), io)
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
			ctx = appconfig.WithName(ctx, "test-app")
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListCertificatesFunc: func(_ context.Context, _ string, opts *flaps.ListCertificatesOpts) (*fly.ListCertificatesResponse, error) {
					calls++
					require.Less(t, calls, 10, "pagination did not stop")
					return page(opts.Cursor), nil
				},
			})

			require.ErrorContains(t, runCertificatesList(ctx), "stopped making progress")
			require.Empty(t, out.String())
		})
	}
}
