package imgsrc

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
)

// Ensure builder setup returns the API error without reporting an acquisition target.
func TestInitBuilder(t *testing.T) {
	ctx := context.Background()
	ctx = flyutil.NewContextWithClient(ctx, flyutil.NewClientFromOptions(ctx, fly.ClientOptions{BaseURL: "invalid://localhost"}))

	mockUiex := &mock.UiexClient{
		EnsureDepotBuilderFunc: func(ctx context.Context, in uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
			return nil, errors.New(`unsupported protocol scheme "invalid"`)
		},
	}
	ctx = uiexutil.NewContextWithClient(ctx, mockUiex)

	build := newBuild(1, false)

	// The invocation below doesn't test things much, but it may be better than nothing.
	_, _, err := initBuilder(ctx, ctx, build, "app1", func(string) { t.Fatal("unexpected worker acquisition") }, DepotBuilderScopeOrganization)
	require.ErrorContains(t, err, `unsupported protocol scheme "invalid"`)
	require.Empty(t, build.BuilderMeta.DepotAcquisitionTarget)
}
