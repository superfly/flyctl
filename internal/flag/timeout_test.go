package flag

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestSecondsTimeout(t *testing.T) {
	for input, want := range map[string]int{"0": 0, "-1": -1, "30": 30, "010": 8, "0x10": 16, "30s": 30, "2m": 120, "1.5m": 90, "1000ms": 1} {
		cmd := &cobra.Command{}
		Add(cmd, SecondsTimeout("Timeout"))
		require.NoError(t, cmd.ParseFlags([]string{"--timeout", input}), input)
		require.Equal(t, want, TimeoutSeconds(NewContext(t.Context(), cmd.Flags())), input)
	}
	for _, input := range []string{"soon", "500ms", "1.9s", "-1s", "-500ms", "9223372037", "-9223372037", "18446744074", "999999999999999999999"} {
		cmd := &cobra.Command{}
		Add(cmd, SecondsTimeout("Timeout"))
		require.Error(t, cmd.ParseFlags([]string{"--timeout", input}), input)
	}
}
