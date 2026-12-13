package scanner

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScanAstroWithoutStartScript(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}

	// The scripts that `npm create astro@latest` writes: there is no start script.
	const scripts = `"scripts": {"dev": "astro dev", "build": "astro build", "preview": "astro preview", "astro": "astro"}`

	for _, tc := range []struct {
		name        string
		packageJson string
		wantFamily  string
		wantPort    int
	}{
		{
			name:        "static",
			packageJson: `{"name": "site", "type": "module", ` + scripts + `, "dependencies": {"astro": "^5.16.10"}}`,
			wantFamily:  "Astro Static Site",
			wantPort:    80,
		},
		{
			name:        "static without type module",
			packageJson: `{"name": "site", ` + scripts + `, "dependencies": {"astro": "^5.16.10"}}`,
			wantFamily:  "Astro Static Site",
			wantPort:    80,
		},
		{
			name:        "SSR with the node adapter",
			packageJson: `{"name": "site", "type": "module", ` + scripts + `, "dependencies": {"astro": "^5.16.10", "@astrojs/node": "^9.5.0"}}`,
			wantFamily:  "Astro with SSR",
			wantPort:    4321,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, map[string]string{
				"package.json":          tc.packageJson,
				"src/pages/index.astro": "<h1>hi</h1>\n",
			})

			require.NotNil(t, si)
			assert.Equal(t, tc.wantFamily, si.Family)
			assert.Equal(t, tc.wantPort, si.Port)
		})
	}

	t.Run("with its own Dockerfile", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":          `{"name": "site", "type": "module", ` + scripts + `, "dependencies": {"astro": "^5.16.10"}}`,
			"src/pages/index.astro": "<h1>hi</h1>\n",
			"Dockerfile":            "FROM nginx:alpine\nEXPOSE 8080\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Dockerfile", si.Family)
		assert.Equal(t, 8080, si.Port)
	})
}

func TestScanSvelteKitWithoutStartScript(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}

	// What `npx sv create --template minimal` writes: there is no start script,
	// and @sveltejs/kit is a devDependency.
	const packageJson = `{"name": "site", "private": true, "type": "module",
		"scripts": {"dev": "vite dev", "build": "vite build", "preview": "vite preview"},
		"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "@sveltejs/kit": "^3.2.0", "svelte": "^5.57.3", "vite": "^8.3.8"}}`

	t.Run("starter template", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":            packageJson,
			"vite.config.ts":          "import adapter from '@sveltejs/adapter-auto';\n",
			"src/routes/+page.svelte": "<h1>hi</h1>\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "SvelteKit", si.Family)
		assert.False(t, si.SkipDeploy)
	})

	t.Run("with its own Dockerfile", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":            packageJson,
			"src/routes/+page.svelte": "<h1>hi</h1>\n",
			"Dockerfile":              "FROM node:22-slim\nEXPOSE 3000\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Dockerfile", si.Family)
	})

	// Resuming a launch rescans after the generator has written its
	// Dockerfile, and has to see the same kind of app.
	t.Run("with the generator's Dockerfile", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":            packageJson,
			"src/routes/+page.svelte": "<h1>hi</h1>\n",
			"Dockerfile":              "FROM node:22-slim\nLABEL fly_launch_runtime=\"SvelteKit\"\nEXPOSE 3000\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "SvelteKit", si.Family)
	})

	// A SvelteKit front end beside a server in another language is still
	// launched as that server.
	t.Run("beside a Go server", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":            packageJson,
			"src/routes/+page.svelte": "<h1>hi</h1>\n",
			"go.mod":                  "module x\n\ngo 1.22\n",
			"go.sum":                  "",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Go", si.Family)
	})

	// The generator starts "main" in preference to the SvelteKit build, and
	// only reads @sveltejs/kit from devDependencies, so neither shape is
	// one it can build yet.
	for name, pj := range map[string]string{
		"with a main field": `{"name": "site", "main": "index.js", "scripts": {"dev": "vite dev", "build": "vite build"},
			"devDependencies": {"@sveltejs/kit": "^3.2.0"}}`,
		"kit in dependencies": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": "vite build"},
			"dependencies": {"@sveltejs/kit": "^3.2.0"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			si := scanFiles(t, map[string]string{
				"package.json":            pj,
				"src/routes/+page.svelte": "<h1>hi</h1>\n",
			})
			assert.Nil(t, si)
		})
	}
}

// A package.json that only serves files for local development still falls
// through to the static scanner.
func TestScanPackageJsonWithoutStartScriptIsStatic(t *testing.T) {
	si := scanFiles(t, map[string]string{
		"package.json": `{"name": "site", "type": "module", "scripts": {"dev": "serve ."}, "devDependencies": {"serve": "^14.0.0"}}`,
		"index.html":   "<h1>hi</h1>\n",
	})

	require.NotNil(t, si)
	assert.Equal(t, "Static", si.Family)
}
