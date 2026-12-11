package imgsrc

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExplainBuildpackError(t *testing.T) {
	for _, tc := range []struct {
		code     int
		guidance []string
	}{
		{20, []string{"detection", "build context", "builder", "buildpacks", "Dockerfile"}},
		{51, []string{"build phase", "preceding buildpack output"}},
	} {
		cause := fmt.Errorf("failed with status code: %d", tc.code)
		original := fmt.Errorf("executing lifecycle: %w", cause)
		t.Run(original.Error(), func(t *testing.T) {
			err := explainBuildpackError(original)
			require.ErrorIs(t, err, original)
			require.ErrorIs(t, err, cause)
			require.ErrorContains(t, err, original.Error())
			for _, text := range tc.guidance {
				require.ErrorContains(t, err, text)
			}
		})
	}

	for _, message := range []string{
		"executing lifecycle: failed with status code: 21",
		"executing lifecycle: failed with status code: 200",
		"failed with status code: 51",
		"pulling builder: executing lifecycle: failed with status code: 20",
		"executing lifecycle: container start: connection reset",
	} {
		original := errors.New(message)
		require.Same(t, original, explainBuildpackError(original))
	}
}
