package redis

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
)

func TestProxyPasswordGoesToOutputNotLog(t *testing.T) {
	const password = "s3cret-redis-password"

	logFile := filepath.Join(t.TempDir(), "flyctl.log")
	f, err := os.Create(logFile)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })

	orig := terminal.DefaultLogger
	t.Cleanup(func() { terminal.DefaultLogger = orig })
	terminal.DefaultLogger = logger.New(f, logger.Debug, false)

	var out bytes.Buffer
	printProxyInfo(&out, "16379", password)

	require.Contains(t, out.String(), password)
	require.Contains(t, out.String(), "16379")

	logged, err := os.ReadFile(logFile)
	require.NoError(t, err)
	require.NotContains(t, string(logged), password)
}

// respondWith answers every GraphQL request with body and records each
// request's operation name.
func respondWith(body string, opNames *[]string) genq.Client {
	return mock.GraphQLClient(func(_ context.Context, req *genq.Request, resp *genq.Response) error {
		*opNames = append(*opNames, req.OpName)

		return json.Unmarshal([]byte(body), resp.Data)
	})
}

// proxyParams runs getRedisProxyParams as a command's run function.
func proxyParams(ctx context.Context) error {
	_, _, err := getRedisProxyParams(ctx, "16379")

	return err
}

// Without a name or a terminal, the error says to pass a name, before any
// request: a failing list call would otherwise hide that hint. That holds
// with --org too, which is only checked when there's a list to narrow.
func TestProxyWithoutNameOrTerminalSendsNothing(t *testing.T) {
	for _, args := range [][]string{nil, {"--org", "acme"}} {
		api := &recordingAPI{}

		_, _, err := runCommand(t, newProxy(), proxyParams, api, args...)
		require.ErrorIs(t, err, errNoName, args)

		assert.True(t, prompt.IsNonInteractive(err))
		assert.Empty(t, api.requests, args)
	}
}

// An empty name is usually an unset variable; it must not fall back to the list.
func TestProxyRejectsEmptyName(t *testing.T) {
	api := &recordingAPI{}

	_, _, err := runCommand(t, newProxy(), proxyParams, api, "")
	require.ErrorContains(t, err, "the database name is empty")

	assert.Empty(t, api.requests)
}

func TestSelectDatabaseNoneFound(t *testing.T) {
	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), io)
	var ops []string

	_, err := selectDatabase(ctx, respondWith(`{"addOns":{"nodes":[]}}`, &ops), "")
	require.ErrorContains(t, err, "no Upstash Redis databases found")
}

func TestConnectAndProxyTakeAnOptionalName(t *testing.T) {
	for _, cmd := range []*cobra.Command{newConnect(), newProxy()} {
		assert.NoError(t, cmd.Args(cmd, nil), cmd.Name())
		assert.NoError(t, cmd.Args(cmd, []string{"cache"}), cmd.Name())
		assert.Error(t, cmd.Args(cmd, []string{"one", "two"}), cmd.Name())
	}
}

// The schema allows a null provider. Rejecting that would lock users out of
// real Redis databases, so only a provider that comes back and differs is
// rejected.
func TestGetRedisAllowsMissingProvider(t *testing.T) {
	var ops []string
	reply := `{"addOn":{"id":"addon_1","name":"cache","addOnProvider":null}}`

	addOn, err := getRedis(context.Background(), respondWith(reply, &ops), "cache")
	require.NoError(t, err)

	assert.Equal(t, "addon_1", addOn.Id)
}

func TestGetRedisReportsMissingDatabase(t *testing.T) {
	var ops []string

	_, err := getRedis(context.Background(), respondWith(`{"addOn":null}`, &ops), "cahce")
	require.ErrorContains(t, err, `no Upstash Redis database named "cahce"`)
}
