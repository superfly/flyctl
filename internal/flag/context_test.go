package flag

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestGetRegion(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"", ""},
		{"sjc", "sjc"},
		{" \t", " \t"},
		{",,", ",,"},
		{" , , ", " , , "},
		{" SJC\t", "sjc"},
		{" FrA, SIN,any ", "fra,sin,any"},
		{",LAX,SJC", ",lax,sjc"},
	} {
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		fs.String("region", "", "")
		if tc.input != "" {
			require.NoError(t, fs.Set("region", tc.input))
		}
		require.Equal(t, tc.want, GetRegion(NewContext(t.Context(), fs)), "input %q", tc.input)
	}
}
