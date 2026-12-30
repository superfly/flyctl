package sentry_ext

import (
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
)

func New() (cmd *cobra.Command) {

	const (
		short = "Manage existing Sentry projects"
		long  = `Manage existing Sentry error-tracking projects for your Fly apps.
New Sentry extension integrations are no longer available (sign up at
https://sentry.io/signup/ instead), but existing projects can still be
listed with ` + "`fly ext sentry list`" + `, opened with ` + "`fly ext sentry dashboard`" + `,
or removed with ` + "`fly ext sentry destroy`" + `.`
	)

	cmd = command.New("sentry", short, long, nil)
	cmd.AddCommand(create(), Dashboard(), destroy(), list())

	// Being retired. Hidden rather than removed so existing installs can still be
	// managed and destroyed.
	cmd.Hidden = true

	return cmd
}
