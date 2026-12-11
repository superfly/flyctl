package cmdv1

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/mock"
	mpgv1 "github.com/superfly/flyctl/internal/uiex/mpg/v1"
	"github.com/superfly/flyctl/iostreams"
)

func backupListContext(t *testing.T, jsonOutput, showAll bool, backups []mpgv1.ManagedClusterBackup) (context.Context, *bytes.Buffer) {
	t.Helper()

	io, _, stdout, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOutput})
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Bool("all", showAll, "")
	ctx = flagctx.NewContext(ctx, flags)
	ctx = mpgv1.NewContextWithClient(ctx, &mock.MpgV1Client{
		ListManagedClusterBackupsFunc: func(context.Context, string) (mpgv1.ListManagedClusterBackupsResponse, error) {
			return mpgv1.ListManagedClusterBackupsResponse{Data: backups}, nil
		},
	})

	return ctx, stdout
}

func TestRunBackupListJSONPrintsEmptyArrayWhenThereAreNoBackups(t *testing.T) {
	ctx, stdout := backupListContext(t, true, true, nil)

	require.NoError(t, RunBackupList(ctx, "cluster-1"))
	require.JSONEq(t, `[]`, stdout.String())
}

func TestRunBackupListJSONPrintsEmptyArrayWhenNoBackupIsRecent(t *testing.T) {
	old := mpgv1.ManagedClusterBackup{Id: "old", Type: "full", Start: time.Now().Add(-25 * time.Hour).UTC().Format(time.RFC3339)}
	ctx, stdout := backupListContext(t, true, false, []mpgv1.ManagedClusterBackup{old})

	require.NoError(t, RunBackupList(ctx, "cluster-1"))
	require.JSONEq(t, `[]`, stdout.String())
}

func TestRunBackupListWithoutJSONStillSaysWhenThereAreNoBackups(t *testing.T) {
	ctx, stdout := backupListContext(t, false, true, nil)

	require.NoError(t, RunBackupList(ctx, "cluster-1"))
	require.Contains(t, stdout.String(), "No backups found for cluster cluster-1")
}
