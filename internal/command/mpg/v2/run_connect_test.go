package cmdv2

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

func TestMaybeWarnNotReady(t *testing.T) {
	const name = "test-cluster"
	tests := []struct {
		name     string
		status   string
		wantWarn bool
	}{
		{name: "ready silent", status: "ready", wantWarn: false},
		{name: "creating warns", status: "creating", wantWarn: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			cluster := &mpgv2.ManagedCluster{Name: name, Status: tt.status}
			maybeWarnNotReady(&buf, cluster)

			got := buf.String()
			if !tt.wantWarn {
				require.Empty(t, got, "no warning expected for status=%q", tt.status)

				return
			}
			// Check the warning text independently of ANSI color codes.
			require.Contains(t, got, "WARN", "warning must contain the literal 'WARN' marker")
			require.Contains(t, got, "Cluster is not in ready state, currently: "+tt.status)
			require.True(t, bytes.HasSuffix(buf.Bytes(), []byte("\n")), "warning must end with a newline (pre-migration format)")
		})
	}
}

func TestRunConnectScriptedSkipsPickers(t *testing.T) {
	for _, name := range []string{"command", "file"} {
		t.Run(name, func(t *testing.T) {
			streams, _, _, _ := iostreams.Test()
			streams.SetStdinTTY(true)
			streams.SetStdoutTTY(true)
			ctx := iostreams.NewContext(context.Background(), streams)
			fs := pflag.NewFlagSet("connect", pflag.ContinueOnError)
			fs.String("username", "", "")
			fs.String("database", "", "")
			fs.StringArray("command", nil, "")
			fs.StringArray("file", nil, "")
			require.NoError(t, fs.Set(name, "sql"))
			ctx = flagctx.NewContext(ctx, fs)
			ctx = mpgv2.NewContextWithClient(ctx, &mock.MpgV2Client{
				ListUsersFunc: func(context.Context, string) (mpgv2.ListUsersResponse, error) {
					t.Fatal("user picker called")
					return mpgv2.ListUsersResponse{}, nil
				},
				ListDatabasesFunc: func(context.Context, string) (mpgv2.ListDatabasesResponse, error) {
					t.Fatal("database picker called")
					return mpgv2.ListDatabasesResponse{}, nil
				},
			})
			called := false
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetManagedPostgresClusterFunc: func(context.Context, string) (flaps.ManagedPostgresCluster, error) {
					called = true
					return flaps.ManagedPostgresCluster{}, errors.New("stop before network")
				},
			})
			err := RunConnect(ctx, "cluster", "org", "16380", "psql")
			require.ErrorContains(t, err, "stop before network")
			require.True(t, called)
		})
	}
}

func TestLimitedConnectDatabase(t *testing.T) {
	for _, tt := range []struct {
		name      string
		databases []string
		want      string
		wantErr   string
	}{
		{name: "none", wantErr: "user analyst can't connect to any database; give it some with fly mpg users set-databases"},
		{name: "has the default", databases: []string{"app1", "fly-db"}, want: "fly-db"},
		{name: "exactly one", databases: []string{"app1"}, want: "app1"},
		{name: "several without the default", databases: []string{"app1", "app2"}, wantErr: "user analyst can connect only to some databases; pass --database with one of: app1, app2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := limitedConnectDatabase(&mpgv2.User{Name: "analyst", DatabasesLimited: true, Databases: tt.databases}, "fly-db")
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestConnectLimitedUser(t *testing.T) {
	limited := flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, DatabasesLimited: true, Databases: []string{"app1"}}
	for _, tt := range []struct {
		name    string
		user    flaps.ManagedPostgresUser
		listErr error
		want    *mpgv2.User
	}{
		{name: "the list fails", user: limited, listErr: errors.New("list boom")},
		{name: "not limited", user: flaps.ManagedPostgresUser{Username: "analyst", Role: flaps.ManagedPostgresUserRoleWriter}},
		{name: "limited", user: limited, want: &mpgv2.User{Name: "analyst", Role: "custom", DatabasesLimited: true, Databases: []string{"app1"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := flapsutil.NewContextWithClient(context.Background(), &mock.FlapsClient{ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
				return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{tt.user}}, tt.listErr
			}})

			require.Equal(t, tt.want, connectLimitedUser(ctx, "mpg-123", "analyst"))
		})
	}
}
