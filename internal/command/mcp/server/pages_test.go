package mcpServer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pagesTool(t *testing.T, name string) FlyCommand {
	t.Helper()
	for _, c := range PagesCommands {
		if c.ToolName == name {
			return c
		}
	}
	t.Fatalf("no tool %s", name)

	return FlyCommand{}
}

func TestPagesBuilders(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args map[string]string
		want []string
	}{
		{"fly-pages-deploy", map[string]string{"dir": "/site", "name": "blog", "spa": "true", "org": "acme"},
			[]string{"pages", "deploy", "/site", "--spa", "--name", "blog", "--org", "acme", "--json"}},
		{"fly-pages-deploy", map[string]string{"dir": "/site", "spa": "false"}, []string{"pages", "deploy", "/site", "--json"}},
		{"fly-pages-sites-list", map[string]string{}, []string{"pages", "sites", "list", "--json"}},
		{"fly-pages-sites-show", map[string]string{"name": "blog"}, []string{"pages", "sites", "show", "--name", "blog", "--json"}},
		{"fly-pages-analytics", map[string]string{"name": "blog", "days": "30"}, []string{"pages", "analytics", "--days", "30", "--name", "blog", "--json"}},
		{"fly-pages-usage", map[string]string{"org": "acme"}, []string{"pages", "usage", "--org", "acme", "--json"}},
	} {
		got, err := pagesTool(t, tc.tool).Builder(tc.args)
		require.NoError(t, err, tc.tool)
		assert.Equal(t, tc.want, got, tc.tool)
	}

	_, err := pagesTool(t, "fly-pages-deploy").Builder(map[string]string{})
	assert.Error(t, err)
	_, err = pagesTool(t, "fly-pages-sites-show").Builder(map[string]string{})
	assert.Error(t, err)
	_, err = pagesTool(t, "fly-pages-analytics").Builder(map[string]string{"name": "x", "days": "zero"})
	assert.Error(t, err)
}
