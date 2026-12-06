package cmdv1

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	mpgv1 "github.com/superfly/flyctl/internal/uiex/mpg/v1"
)

func TestBuildConnectURLEscapesCredentials(t *testing.T) {
	credentials := &mpgv1.GetManagedClusterCredentialsResponse{User: "fly-user", Password: "p#a/s?s%w@rd:x", DBName: "fly-db"}

	config, err := pgconn.ParseConfig(buildConnectURL(credentials, "my db", "16380"))
	require.NoError(t, err)
	require.Equal(t, "fly-user", config.User)
	require.Equal(t, "p#a/s?s%w@rd:x", config.Password)
	require.Equal(t, "my db", config.Database)
	require.Equal(t, "localhost", config.Host)
	require.Equal(t, uint16(16380), config.Port)
}
