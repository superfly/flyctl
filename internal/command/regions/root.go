package regions

import (
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"

	"github.com/spf13/cobra"
)

func New() *cobra.Command {
	const (
		short = "List the regions an app's Machines run in"
		long  = `List the regions an app's Machines run in. To change where an app runs,
use 'fly scale count'.`
	)
	cmd := command.New("regions", short, long, nil)
	cmd.AddCommand(
		newRegionsList(),
	)
	cmd.Hidden = true

	return cmd
}

func newRegionsList() *cobra.Command {
	const (
		short = `Shows the list of regions the app is allowed to run in`
		long  = `Shows the list of regions the app is allowed to run in`
	)
	cmd := command.New("list", short, long, v2RunRegionsList,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Args = cobra.NoArgs
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
	)

	return cmd
}
