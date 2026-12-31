package imgsrc

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestAllowedDockerDaemonMode(t *testing.T) {
	tests := []struct {
		allowLocal        bool
		allowRemote       bool
		preferslocal      bool
		useDepot          bool
		useNixpacks       bool
		useManagedBuilder bool
		expected          DockerDaemonType
	}{
		{false, false, false, false, false, false, DockerDaemonTypeNone},
		{false, false, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypePrefersLocal},
		{false, true, false, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeRemote},
		{false, true, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypePrefersLocal},
		{true, false, false, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal},
		{true, false, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal | DockerDaemonTypePrefersLocal},
		{true, true, false, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal | DockerDaemonTypeRemote},
		{true, true, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal | DockerDaemonTypeRemote | DockerDaemonTypePrefersLocal},
		{true, true, false, true, false, false, DockerDaemonTypeNone | DockerDaemonTypeDepot | DockerDaemonTypeRemote | DockerDaemonTypeLocal},
		{true, true, false, false, false, true, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypeLocal | DockerDaemonTypeManaged},
		{true, true, false, true, false, true, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypeLocal | DockerDaemonTypeManaged},
		{false, false, false, false, false, true, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypeManaged},
	}

	for _, test := range tests {
		m := NewDockerDaemonType(test.allowLocal, test.allowRemote, test.preferslocal, test.useDepot, test.useNixpacks, test.useManagedBuilder)
		assert.Equal(t, test.expected, m)
	}
}

func TestUsesRecreatableBuilder(t *testing.T) {
	assert.False(t, (&dockerClientFactory{}).usesRecreatableBuilder())
	assert.True(t, (&dockerClientFactory{remote: true}).usesRecreatableBuilder())
	assert.False(t, (&dockerClientFactory{remote: true, usedManagedBuilder: true}).usesRecreatableBuilder())
}

func TestSettings404AfterBuilderChanged(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := config.NewContext(iostreams.NewContext(t.Context(), ios), &config.Config{Tokens: new(tokens.Tokens)})
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = builderTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "https://other.fly.dev/flyio/v1/settings", r.URL.String())

		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
	})
	api := &mock.FlapsClient{DeleteAppFunc: func(context.Context, string) error {
		t.Fatal("deleted another deploy's builder")
		return nil
	}}
	session := NewBuilderSession(nil, false)
	first := NewResolver(DockerDaemonTypeRemote, nil, "target", ios, false, session)
	first.dockerFactory.session.compatibleBuilder.Store(new("first"))
	retry := NewResolver(DockerDaemonTypeRemote, nil, "target", ios, false, session)
	f := retry.dockerFactory
	_, err := f.newRemoteDockerClient(ctx, api, ios, nil, false, false, &flaps.App{Name: "other"}, nil)
	require.ErrorIs(t, err, errBuilderHTTPSUnsupported)
}
