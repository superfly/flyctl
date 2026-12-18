package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/internal/proto"

	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/wg"
)

func dropOrgResponse(t *testing.T, w http.ResponseWriter) {
	c, _, err := w.(http.Hijacker).Hijack()
	if assert.NoError(t, err) {
		assert.NoError(t, c.Close())
	}
}

func TestEstablishOrganizationLookup(t *testing.T) {
	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	t.Setenv("FLYCTL_WG_REGION", "iad")
	for _, verb := range []string{"establish-trace", "reestablish-trace"} {
		for _, drops := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/%d", verb, drops), func(t *testing.T) {
				ctx, srv := newPersonalServer(t)
				token, wantToken := "fo1_session", "fo1_session"
				if verb == "reestablish-trace" {
					token, wantToken = "", "fo1_a"
				}
				var reads, viewers, creates atomic.Int32
				gateway, _ := wireguard.C25519pair()
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "Bearer "+wantToken, r.Header.Get("Authorization"))
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					var req struct {
						Query     string
						Variables struct{ Slug, OrganizationID, Network string }
					}
					assert.NoError(t, json.Unmarshal(body, &req))
					w.Header().Set("Content-Type", "application/json")
					switch {
					case strings.Contains(req.Query, "organization(slug: $slug)"):
						assert.Equal(t, "personal", req.Variables.Slug)
						if int(reads.Add(1)) <= drops {
							dropOrgResponse(t, w)
							return
						}
						io.WriteString(w, `{"data":{"organization":{"id":"org-id","slug":"personal","rawSlug":"personal-session","type":"PERSONAL"}}}`)
					case strings.Contains(req.Query, "viewer"):
						viewers.Add(1)
						io.WriteString(w, `{"data":{"viewer":{"email":"test@example.org"}}}`)
					case strings.Contains(req.Query, "addWireGuardPeer"):
						creates.Add(1)
						assert.Equal(t, "org-id", req.Variables.OrganizationID)
						assert.Equal(t, "custom", req.Variables.Network)
						fmt.Fprintf(w, `{"data":{"addWireGuardPeer":{"peerip":"fdaa:0:1::2","endpointip":"127.0.0.1","pubkey":%q,"presharedKey":%q}}}`, gateway, gateway)
					default:
						t.Errorf("unexpected query %s", req.Query)
					}
				}))
				defer api.Close()
				fly.SetBaseURL(api.URL)
				defer fly.SetBaseURL("")
				reply := personalCommand(t, ctx, srv, token, verb, "personal", "custom", parent)
				require.Equal(t, min(drops+1, 2), int(reads.Load()))
				if drops == 2 {
					var failure agent.ErrorDiagnosticsResponse
					require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(reply, "err ")), &failure))
					require.Equal(t, "organization_lookup", failure.Operation)
					require.Equal(t, "dial", failure.Reason)
					require.Contains(t, failure.Message, "EOF")
					require.NotNil(t, failure.Trace)
					lookup := failure.Trace.OrganizationLookup
					require.NotNil(t, lookup)
					require.True(t, lookup.Failed)
					require.True(t, lookup.GotConn)
					require.True(t, lookup.WroteRequest)
					require.False(t, lookup.FirstByte)
					require.Zero(t, failure.Trace.Setup)
					require.Zero(t, int(viewers.Load()))
					require.Zero(t, int(creates.Load()))

					return
				}
				var result struct{ Trace *wg.TunnelTrace }
				require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(reply, "ok ")), &result))
				require.NotNil(t, result.Trace)
				require.NotNil(t, result.Trace.OrganizationLookup)
				require.True(t, result.Trace.OrganizationLookup.FirstByte)
				require.False(t, result.Trace.OrganizationLookup.Failed)
				require.NotZero(t, result.Trace.DeviceUp.Start)
				require.Equal(t, 1, int(viewers.Load()))
				require.Equal(t, 1, int(creates.Load()))
				require.Len(t, srv.tunnels, 1)
				require.Contains(t, srv.tunnels, tunnelKey{orgSlug: "personal-session", networkName: "custom"})
			})
		}
	}
}

func TestOrganizationLookupStops(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dropFirst  bool
		status     int
		body, want string
	}{
		{"empty response", false, 200, "", "decoding response: EOF"},
		{"partial JSON", false, 200, "{", "unexpected EOF"},
		{"GraphQL error", false, 200, `{"errors":[{"message":"EOF"}]}`, "EOF"},
		{"refused", false, 403, "", "403"},
		{"gateway", false, 502, "", "502"},
		{"gateway after drop", true, 503, "", "503"},
		{"redirect after drop", true, 307, "", "retry limit"},
		{"refused after drop", true, 200, `{"errors":[{"message":"denied"}]}`, "denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if reads.Add(1) == 1 && tc.dropFirst {
					dropOrgResponse(t, w)
					return
				}
				if tc.status == http.StatusTemporaryRedirect && reads.Load() == 2 {
					w.Header().Set("Location", "/other")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer api.Close()
			fly.SetBaseURL(api.URL)
			defer fly.SetBaseURL("")
			s := &session{srv: &server{tokens: tokens.Parse("fo1_agent")}}
			_, err := s.fetchOrg(t.Context(), "team")
			want := 1
			if tc.dropFirst {
				want++
			}
			require.Equal(t, want, int(reads.Load()))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestOrganizationLookupCanceled(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			expired := want == context.DeadlineExceeded
			if expired {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 500*time.Millisecond)
				defer stop()
			}
			var reads atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				reads.Add(1)
				if expired {
					<-ctx.Done()
				} else {
					cancel()
				}
				dropOrgResponse(t, w)
			}))
			defer api.Close()
			fly.SetBaseURL(api.URL)
			defer fly.SetBaseURL("")
			s := &session{srv: &server{tokens: tokens.Parse("fo1_agent")}}
			_, err := s.fetchOrg(ctx, "team")
			require.ErrorIs(t, err, want)
			require.Equal(t, 1, int(reads.Load()))
		})
	}
}

func TestEstablishClientDisconnect(t *testing.T) {
	ctx, srv := newPersonalServer(t)
	c, conn := net.Pipe()
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	var count atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		count.Add(1)
		c.Close()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("lookup still active after disconnect")
		}
		dropOrgResponse(t, w)
	}))
	defer api.Close()
	fly.SetBaseURL(api.URL)
	defer fly.SetBaseURL("")
	done := make(chan struct{})
	go func() { defer close(done); runSession(ctx, srv, conn, 1) }()
	require.NoError(t, proto.Write(c, "establish", "team", ""))
	<-done
	require.Equal(t, 1, int(count.Load()))
	require.Empty(t, srv.tunnels)
}

// Install the same fixture for the default fly-go client and the
// lookup-specific transport, so the test also counts unintended retries.
func useOrgTransport(t *testing.T, tr http.RoundTripper) {
	t.Helper()
	base := http.DefaultTransport
	http.DefaultTransport = tr
	fly.SetTransport(tracing.NewAPITransport(tr))
	t.Cleanup(func() {
		http.DefaultTransport = base
		fly.SetTransport(base)
	})
}

// A temporary dial failure spends the existing HTTP retry budget without
// sending an organization query.
func TestOrganizationLookupTemporary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
		drop     bool
		reads    int32
		wantErr  string
	}{
		{"success", 1, false, 1, ""},
		{"drop after one failure", 1, true, 2, ""},
		{"last attempt recovers", 2, true, 2, ""},
		{"drop on last attempt", 3, true, 1, "EOF"},
		{"all dials fail", 4, false, 0, "temporary failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials, reads atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if reads.Add(1) == 1 && tc.drop {
					dropOrgResponse(t, w)
					return
				}
				io.WriteString(w, `{"data":{"organization":{"id":"id","slug":"team"}}}`)
			}))
			defer api.Close()
			fly.SetBaseURL(api.URL)
			defer fly.SetBaseURL("")
			tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if dials.Add(1) <= tc.failures {
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "temporary failure", IsTemporary: true}}
				}
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}}
			defer tr.CloseIdleConnections()
			useOrgTransport(t, tr)
			s := &session{srv: &server{tokens: tokens.Parse("fo1_agent")}}
			org, err := s.fetchOrg(t.Context(), "team")
			require.Equal(t, tc.failures+tc.reads, dials.Load())
			require.Equal(t, tc.reads, reads.Load())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "team", org.Slug)
		})
	}
}

type orgTestTransport func(*http.Request) (*http.Response, error)

func (f orgTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Exercise fly-go's independent query retries through the real lookup.
// Inject the reset at a precise boundary instead of racing a TCP close.
func TestOrganizationRecoveryReset(t *testing.T) {
	code := syscall.ECONNRESET
	if runtime.GOOS == "windows" {
		code = 10054 // WSAECONNRESET
	}
	reset := &net.OpError{Op: "read", Net: "tcp", Err: code}
	for _, phase := range []string{"headers", "body", "temporary between resets", "reset then EOF"} {
		t.Run(phase, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				dropOrgResponse(t, w)
			}))
			defer api.Close()
			fly.SetBaseURL(api.URL)
			defer fly.SetBaseURL("")
			var attempts atomic.Int32
			base := http.DefaultTransport
			useOrgTransport(t, orgTestTransport(func(req *http.Request) (*http.Response, error) {
				n := attempts.Add(1)
				if phase == "reset then EOF" {
					resp, err := base.RoundTrip(req)
					if n == 1 && err == io.EOF {
						// The reset retry already sent the second query.
						return nil, reset
					}

					return resp, err
				}
				if phase == "temporary between resets" {
					req.Body.Close()
					if n == 3 {
						return nil, &net.DNSError{Err: "temporary failure", IsTemporary: true}
					}

					return nil, reset
				}
				if n == 1 {
					return base.RoundTrip(req)
				}
				req.Body.Close()
				if phase == "headers" {
					return nil, reset
				}

				return &http.Response{StatusCode: 200, Header: make(http.Header), Request: req, Body: io.NopCloser(iotest.ErrReader(reset))}, nil
			}))

			s := &session{srv: &server{tokens: tokens.Parse("fo1_agent")}}
			_, err := s.fetchOrg(t.Context(), "team")
			want := int32(2)
			if phase == "temporary between resets" {
				want = 4
			}
			require.Equal(t, want, attempts.Load())
			if phase == "reset then EOF" {
				require.ErrorIs(t, err, io.EOF)
			} else {
				require.ErrorContains(t, err, reset.Error())
			}
			reason, _ := diagnosticFailureReason(err)
			require.Equal(t, "dial", reason)
		})
	}
}
