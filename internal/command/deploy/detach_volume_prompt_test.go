//go:build !windows

package deploy

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestValidateVolumeConfigDetachDeclined(t *testing.T) {
	md, err := stabMachineDeployment(&appconfig.Config{})
	require.NoError(t, err)
	ios, _, _ := mock.ConfirmationIO("n")
	md.io = ios
	md.colorize = ios.ColorScheme()
	md.machineSet = machine.NewMachineSet(nil, ios, "", []*fly.Machine{{
		ID: "machine-with-volume",
		Config: &fly.MachineConfig{
			Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "app"},
			Mounts:   []fly.MachineMount{{Volume: "vol_data", Path: "/data"}},
		},
	}}, true)
	flags := pflag.NewFlagSet("deploy", pflag.ContinueOnError)
	flags.BoolP("yes", "y", false, "")
	ctx := flagctx.NewContext(iostreams.NewContext(t.Context(), ios), flags)

	err = md.validateVolumeConfig(ctx)
	require.ErrorContains(t, err, "deployment cancelled: machine machine-with-volume [app]")
	require.True(t, flyerr.IsExpected(err))
}
