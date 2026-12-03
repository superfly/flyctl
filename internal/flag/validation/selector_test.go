package validation

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// Ensure normalized positional IDs reach flag readers and a blank ID stops the command.
func TestSelectorArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		arg  string
		want string
	}{
		{name: "padded ID", arg: " vol_123\r", want: "vol_123"},
		{name: "blank ID", arg: " \r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selected string
			cmd := &cobra.Command{
				Use:           "volume",
				Args:          SelectorArgs("volume ID", cobra.MaximumNArgs(1)),
				SilenceUsage:  true,
				SilenceErrors: true,
				RunE: func(cmd *cobra.Command, _ []string) error {
					selected = cmd.Flags().Arg(0)
					return nil
				},
			}
			cmd.SetArgs([]string{tc.arg})
			err := cmd.Execute()
			if tc.want == "" {
				require.ErrorContains(t, err, "volume ID cannot be empty")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, selected)
		})
	}
}
