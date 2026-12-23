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

func TestScanJsFrameworkDockerfilePort(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}

	for _, tc := range []struct {
		name       string
		dockerfile string
		server     string
		want       int
	}{
		{name: "lowercase", dockerfile: "FROM node:22-slim\n  expose 4000\n", want: 4000},
		{name: "source port before lowercase", dockerfile: "FROM node:22-slim\nexpose 4000\n", server: "const port = 5000\n", want: 5000},
		{name: "uppercase before source port", dockerfile: "FROM node:22-slim\nEXPOSE 4000\n", server: "const port = 5000\n", want: 4000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, map[string]string{
				"package.json": `{"name": "app", "scripts": {"start": "node server.js"}, "dependencies": {"express": "^5.0.0"}}`,
				"Dockerfile":   tc.dockerfile,
				"server.js":    tc.server,
			})

			require.NotNil(t, si)
			assert.NotEqual(t, "Dockerfile", si.Family)
			assert.Equal(t, tc.want, si.Port)
		})
	}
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

	// The image starts the adapter-node build, not a server.js left in the root.
	t.Run("with a server.js on another port", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json":            packageJson,
			"src/routes/+page.svelte": "<h1>hi</h1>\n",
			"server.js":               "const port = process.env.PORT || 8080\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "SvelteKit", si.Family)
		assert.Equal(t, 3000, si.Port)
	})

	// A database adapter is not a SvelteKit adapter.
	t.Run("with a Prisma driver adapter", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"package.json": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": "vite build"},
				"dependencies": {"@prisma/adapter-pg": "^7.0.0"},
				"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "@sveltejs/kit": "^3.2.0"}}`,
			"src/routes/+page.svelte": "<h1>hi</h1>\n",
		})

		require.NotNil(t, si)
		assert.Equal(t, "SvelteKit", si.Family)
	})

	// The scanner runs last, so projects that were detected as something
	// else before this still are.
	for _, tc := range []struct {
		name       string
		files      map[string]string
		wantFamily string
	}{
		{
			// The generator labels its Dockerfile; launching again uses it as is.
			name:       "with the generator's Dockerfile",
			files:      map[string]string{"Dockerfile": "FROM node:22-slim\nLABEL fly_launch_runtime=\"SvelteKit\"\nEXPOSE 3000\n"},
			wantFamily: "Dockerfile",
		},
		{
			name:       "beside a Go server",
			files:      map[string]string{"go.mod": "module x\n\ngo 1.22\n", "go.sum": ""},
			wantFamily: "Go",
		},
		{
			name:       "beside a Python package",
			files:      map[string]string{"setup.py": "from setuptools import setup\nsetup()\n"},
			wantFamily: "Python",
		},
		{
			name:       "with a built static site",
			files:      map[string]string{"index.html": "<h1>hi</h1>\n"},
			wantFamily: "Static",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"package.json":            packageJson,
				"src/routes/+page.svelte": "<h1>hi</h1>\n",
			}
			for name, contents := range tc.files {
				files[name] = contents
			}

			si := scanFiles(t, files)
			require.NotNil(t, si)
			assert.Equal(t, tc.wantFamily, si.Family)
		})
	}

	// Shapes the generator does not build as SvelteKit, or would change: each
	// differs from the starter in the one way its name says.
	for name, pj := range map[string]string{
		"with a main field": `{"name": "site", "main": "index.js", "scripts": {"dev": "vite dev", "build": "vite build"},
			"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "@sveltejs/kit": "^3.2.0"}}`,
		"a bare vite dev script": `{"name": "site", "type": "module", "scripts": {"dev": "vite", "build": "vite build"},
			"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "@sveltejs/kit": "^3.2.0"}}`,
		"empty build script": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": ""},
            "devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "@sveltejs/kit": "^3.2.0"}}`,
		"no build script": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev"},
			"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "@sveltejs/kit": "^3.2.0"}}`,
		"another adapter": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": "vite build"},
			"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "@sveltejs/adapter-static": "^3.0.0", "@sveltejs/kit": "^3.2.0"}}`,
		"a community adapter": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": "vite build"},
			"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1", "svelte-adapter-deno": "^0.9.0", "@sveltejs/kit": "^3.2.0"}}`,
		"SvelteKit 2": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": "vite build"},
			"devDependencies": {"@sveltejs/adapter-auto": "^6.0.0", "@sveltejs/kit": "^2.22.0"}}`,
		"no adapter listed": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": "vite build"},
			"devDependencies": {"@sveltejs/kit": "^3.2.0"}}`,
		"kit in dependencies": `{"name": "site", "type": "module", "scripts": {"dev": "vite dev", "build": "vite build"},
			"devDependencies": {"@sveltejs/adapter-auto": "^8.0.1"}, "dependencies": {"@sveltejs/kit": "^3.2.0"}}`,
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
