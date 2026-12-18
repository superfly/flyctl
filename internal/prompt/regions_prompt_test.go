//go:build !windows

package prompt

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestMultiRegionWithExistingReplicas(t *testing.T) {
	for _, tc := range []struct {
		name              string
		current, excluded []string
		keys              string
		want              []string
		stop              bool
	}{
		{"keep deprecated by default", []string{"ord", "xyz"}, nil, "\r", []string{"ord", "xyz"}, false},
		{"decline hidden by default", []string{"ord", "xyz"}, []string{"xyz"}, "\r", nil, true},
		{"decline unknown", []string{"ord", "missing"}, nil, "n\r", nil, true},
		{"interrupt", []string{"ord", "xyz"}, []string{"xyz"}, "\x03", nil, true},
		{"remove hidden", []string{"ord", "xyz"}, []string{"xyz"}, "y\r\r", []string{"ord"}, false},
		{"remove all", []string{"iad", "xyz"}, []string{"xyz"}, "y\r \r", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := regionFlagContext(t, "replica-regions", "")
			// The confirmation queries the terminal once. MultiSelect reads raw keys.
			ios, out, _ := mock.PromptIO(tc.keys)
			ctx = iostreams.NewContext(ctx, ios)
			selected, err := MultiRegion(ctx, "", false, tc.current, tc.excluded, "replica-regions")
			if tc.stop {
				require.Error(t, err)
				require.Nil(t, selected)
				require.Contains(t, out.String(), tc.current[1])
				return
			}
			require.NoError(t, err)
			var codes []string
			for _, r := range *selected {
				codes = append(codes, r.Code)
			}
			require.ElementsMatch(t, tc.want, codes)
		})
	}
}
