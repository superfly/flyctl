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

func TestScanNuxtWithoutStartScript(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}

	// What `npx nuxi init --template minimal` writes: there is no start
	// script. Without one the app used to fall through to the NuxtJS
	// scanner, whose Dockerfile runs yarn on an image that has none.
	const packageJson = `{"name": "site", "private": true, "type": "module",
		"scripts": {"build": "nuxt build", "dev": "nuxt dev", "generate": "nuxt generate", "preview": "nuxt preview", "postinstall": "nuxt prepare"},
		"dependencies": {"nuxt": "^4.7.1", "vue": "^3.5.46", "vue-router": "^5.5.3"}}`

	t.Run("starter template", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":   packageJson,
			"nuxt.config.ts": "export default defineNuxtConfig({})\n",
			"app/app.vue":    "<template><div>hi</div></template>\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Nuxt", si.Family)
		assert.NotNil(t, si.Callback, "uses the Node Dockerfile generator")
		assert.False(t, si.SkipDeploy)
	})

	t.Run("Go backend", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":   packageJson,
			"nuxt.config.ts": "export default defineNuxtConfig({})\n",
			"go.mod":         "module example.com/app\n\ngo 1.22\n",
			"go.sum":         "",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Go", si.Family)
	})

	t.Run("Flask backend", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":     packageJson,
			"nuxt.config.ts":   "export default defineNuxtConfig({})\n",
			"requirements.txt": "Flask==3.1.2\n",
			"app.py":           "from flask import Flask\napp = Flask(__name__)\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Flask", si.Family)
	})

	t.Run("static site with a Nuxt dependency", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json": `{"scripts":{"dev":"nuxt dev"},"dependencies":{"nuxt":"^4.7.1"}}`,
			"index.html":   "<h1>hi</h1>\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Static", si.Family)
	})

	t.Run("with its own Dockerfile", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":   packageJson,
			"nuxt.config.ts": "export default defineNuxtConfig({})\n",
			"Dockerfile":     "FROM node:22-slim\nEXPOSE 3000\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "Dockerfile", si.Family)
	})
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
