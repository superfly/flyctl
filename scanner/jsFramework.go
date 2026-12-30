package scanner

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/blang/semver"
	"github.com/superfly/flyctl/internal/command/launch/plan"
)

var packageJson map[string]any

// detectPortFromSource scans common entry point files for port definitions
// Returns the detected port or 0 if not found
func detectPortFromSource() int {
	// Common entry point files to check
	entryPoints := []string{"server.js", "index.js", "app.js", "src/server.js", "src/index.js", "src/app.js"}

	// Regex patterns to match port definitions
	// Matches: process.env.PORT || "8080", process.env.PORT || 8080, const port = 8080
	portPatterns := []*regexp.Regexp{
		regexp.MustCompile(`process\.env\.PORT\s*\|\|\s*['"]?(\d{4,5})['"]?`),
		regexp.MustCompile(`const\s+port\s*=\s*['"]?(\d{4,5})['"]?`),
		regexp.MustCompile(`let\s+port\s*=\s*['"]?(\d{4,5})['"]?`),
		regexp.MustCompile(`var\s+port\s*=\s*['"]?(\d{4,5})['"]?`),
		regexp.MustCompile(`PORT\s*[:=]\s*['"]?(\d{4,5})['"]?`), // For Bun/Deno style
	}

	for _, entryPoint := range entryPoints {
		data, err := os.ReadFile(entryPoint)
		if err != nil {
			continue
		}

		content := string(data)
		for _, pattern := range portPatterns {
			if matches := pattern.FindStringSubmatch(content); len(matches) > 1 {
				if port, err := strconv.Atoi(matches[1]); err == nil {
					// Common web server ports
					if port >= 3000 && port <= 9999 {
						return port
					}
				}
			}
		}
	}

	return 0
}

// Each scanner can opt in to its own starter without changing scan order.
type jsStarter uint8

const (
	noJSStarter jsStarter = iota
	nuxtStarter
	svelteKitStarter
)

// configureSvelteKitStarter picks up a SvelteKit app that has no start
// script, as in SvelteKit's starter template. The Dockerfile generator
// switches the app to adapter-node, runs the build and starts ./build/index.js.
//
// It runs after every other scanner, so a project that was detected as
// something else before (its own Dockerfile, a server in another language
// with a SvelteKit front end, a prebuilt static site) still is.
func configureSvelteKitStarter(sourceDir string, config *ScannerConfig) (*SourceInfo, error) {
	return scanJSFramework(sourceDir, config, svelteKitStarter)
}

// svelteKitMajor captures the major version of a range such as "^3.2.0".
var svelteKitMajor = regexp.MustCompile(`^[\^~>=v\s]*(\d+)`)

// otherSvelteKitAdapter matches SvelteKit adapter packages by name, official
// (@sveltejs/adapter-static) and community (svelte-adapter-bun,
// sveltekit-adapter-x). It does not match unrelated packages such as
// @prisma/adapter-pg.
var otherSvelteKitAdapter = regexp.MustCompile(`^@sveltejs/adapter-|(?:^|/)svelte-?kit-adapter-|(?:^|/)svelte-adapter-`)

// isSvelteKitWithoutStartScript reports whether the Dockerfile generator
// builds and starts package.json as a SvelteKit app without a start script.
func isSvelteKitWithoutStartScript(packageJson map[string]any) bool {
	// The generator and the family check below only look in devDependencies.
	devDeps, _ := packageJson["devDependencies"].(map[string]any)
	kit, _ := devDeps["@sveltejs/kit"].(string)

	// The generator installs the current adapter-node, which needs
	// SvelteKit 3 or later; npm refuses it on an older one.
	m := svelteKitMajor.FindStringSubmatch(kit)
	if m == nil {
		return false
	}
	if major, err := strconv.Atoi(m[1]); err != nil || major < 3 {
		return false
	}

	// The generator starts "main" or "module" in preference to the SvelteKit
	// build, and neither file is in the image.
	if packageJson["main"] != nil || packageJson["module"] != nil {
		return false
	}

	// The generator only builds the app when there is a build script, and
	// with a dev script of exactly "vite" it serves a plain Vite site from
	// nginx instead.
	scripts, _ := packageJson["scripts"].(map[string]any)
	build, _ := scripts["build"].(string)
	if strings.TrimSpace(build) == "" || scripts["dev"] == "vite" {
		return false
	}

	// The generator replaces the configured adapter with adapter-node. That
	// is what the starter's adapter-auto is for; a project that chose a
	// static, Cloudflare, Bun or other adapter is left alone.
	deps, _ := packageJson["dependencies"].(map[string]any)
	hasAdapter := false
	for _, section := range []map[string]any{deps, devDeps} {
		for name := range section {
			switch {
			case name == "@sveltejs/adapter-auto" || name == "@sveltejs/adapter-node":
				hasAdapter = true
			case otherSvelteKitAdapter.MatchString(name):
				return false
			}
		}
	}

	return hasAdapter
}

// Handle js frameworks separate from other node applications.  Currently the requirements
// for a framework is pretty low: to have a "start" script.  Because we are actually
// going to be running a js application to generate a Dockerfile there is one more
// criteria: if you are running node, the running node version must be at least 16,
// for bun the running bun version must be at least 0.5.3.  If there turns out to be
// demand for earlier versions of node or bun, we can adjust this requirement.
func configureJsFramework(sourceDir string, config *ScannerConfig) (*SourceInfo, error) {
	return scanJSFramework(sourceDir, config, noJSStarter)
}

func scanJSFramework(sourceDir string, config *ScannerConfig, starter jsStarter) (*SourceInfo, error) {
	// first ensure that there is a package.json
	if !checksPass(sourceDir, fileExists("package.json")) {
		return nil, nil
	}

	// ensure package.json has a main, module, or start script
	data, err := os.ReadFile("package.json")

	if err != nil {
		return nil, nil
	} else {
		packageJson = nil
		err = json.Unmarshal(data, &packageJson)
		if err != nil {
			return nil, nil
		}

		// see if package.json has a "main"
		main, _ := packageJson["main"].(string)

		// check for tyep="module" and a module being defined
		ptype, ok := packageJson["type"].(string)
		if ok && ptype == "module" {
			module, ok := packageJson["type"].(string)
			if ok {
				main = module
			}
		}

		// check for a start script
		scripts, ok := packageJson["scripts"].(map[string]any)
		hasStartScript := ok && scripts["start"] != nil

		if hasStartScript {
			start, ok := scripts["start"].(string)
			if ok {
				main = start
			}
		}

		// Astro's starter templates have no start script; the Dockerfile
		// generator builds them with "astro build" instead.
		deps, _ := packageJson["dependencies"].(map[string]any)
		isAstro := deps["astro"] != nil && !checksPass(sourceDir, fileExists("Dockerfile", "Containerfile"))

		// The generator builds Nuxt starters without a start script. It
		// recognizes nuxt only in dependencies.
		build, _ := scripts["build"].(string)
		isNuxt := starter == nuxtStarter && deps["nuxt"] != nil && build != ""
		isSvelteKit := starter == svelteKitStarter && isSvelteKitWithoutStartScript(packageJson)

		// bail if no entrypoint can be found, or if there's a package.json but no start script
		// (this allows static sites with package.json for dev serving to fall through to configureStatic)
		if !isAstro && !isNuxt && !isSvelteKit && (main == "" || !hasStartScript) {
			return nil, nil
		}
	}

	srcInfo := &SourceInfo{
		Family:   "NodeJS",
		Callback: JsFrameworkCallback,
	}

	_, err = os.Stat("bun.lockb")
	if errors.Is(err, fs.ErrNotExist) {
		// ensure node is in $PATH
		node, err := exec.LookPath("node")
		if err != nil && !errors.Is(err, exec.ErrDot) {
			return nil, nil
		}

		// resolve to absolute path, see: https://tip.golang.org/doc/go1.19#os-exec-path
		node, err = filepath.Abs(node)
		if err != nil {
			return nil, nil
		}

		// ensure node version is at least 16.0.0
		out, err := exec.Command(node, "-v").Output()
		if err != nil {
			return nil, nil
		} else {
			minVersion, err := semver.Make("16.0.0")
			if err != nil {
				panic(err)
			}

			nodeVersionString := strings.TrimSpace(string(out))
			if nodeVersionString[:1] == "v" {
				nodeVersionString = nodeVersionString[1:]
			}

			nodeVersion, err := semver.Make(nodeVersionString)

			if err != nil || nodeVersion.LT(minVersion) {
				return nil, nil
			}

			srcInfo.Runtime = plan.RuntimeStruct{Language: "node", Version: nodeVersionString}
		}
	} else {
		// ensure bun is in $PATH
		bun, err := exec.LookPath("bun")
		if err != nil && !errors.Is(err, exec.ErrDot) {
			return nil, nil
		}

		// resolve to absolute path, see: https://tip.golang.org/doc/go1.19#os-exec-path
		bun, err = filepath.Abs(bun)
		if err != nil {
			return nil, nil
		}

		// ensure bun version is at least 0.5.3, as that's when docker images started
		// getting published: https://hub.docker.com/r/oven/bun/tags
		out, err := exec.Command(bun, "-v").Output()
		if err != nil {
			return nil, nil
		} else {
			minVersion, err := semver.Make("0.5.3")
			if err != nil {
				panic(err)
			}

			bunVersionString := strings.TrimSpace(string(out))
			bunVersion, err := semver.Make(bunVersionString)

			if err != nil || bunVersion.LT(minVersion) {
				return nil, nil
			}

			srcInfo.Runtime = plan.RuntimeStruct{Language: "bun", Version: bunVersionString}
		}

		// set family
		srcInfo.Family = "Bun"
	}

	// extract deps and devdeps
	deps, ok := packageJson["dependencies"].(map[string]any)
	if !ok || deps == nil {
		deps = make(map[string]any)
	}
	devdeps, ok := packageJson["devDependencies"].(map[string]any)
	if !ok || devdeps == nil {
		devdeps = make(map[string]any)
	}
	scripts, ok := packageJson["scripts"].(map[string]any)
	if !ok || scripts == nil {
		scripts = make(map[string]any)
	}

	// infer db from dependencies
	if deps["pg"] != nil {
		srcInfo.DatabaseDesired = DatabaseKindPostgres
	} else if deps["mysql"] != nil {
		srcInfo.DatabaseDesired = DatabaseKindMySQL
	} else if deps["sqlite"] != nil || deps["better-sqlite3"] != nil {
		srcInfo.DatabaseDesired = DatabaseKindSqlite
	}

	// infer redis from dependencies
	if deps["redis"] != nil {
		srcInfo.RedisDesired = true
	}

	// infer object storage (Tigris) from dependencies
	if deps["@aws-sdk/client-s3"] != nil {
		srcInfo.ObjectStorageDesired = true
	}

	// if prisma is used, provider is definitive
	if checksPass(sourceDir+"/prisma", dirContains("*.prisma", "provider")) {
		if checksPass(sourceDir+"/prisma", dirContains("*.prisma", "postgresql")) {
			srcInfo.DatabaseDesired = DatabaseKindPostgres
		} else if checksPass(sourceDir+"/prisma", dirContains("*.prisma", "mysql")) {
			srcInfo.DatabaseDesired = DatabaseKindMySQL
		} else if checksPass(sourceDir+"/prisma", dirContains("*.prisma", "sqlite")) {
			srcInfo.DatabaseDesired = DatabaseKindSqlite
			srcInfo.ObjectStorageDesired = true
		}
	}

	// don't prompt for redis or db unless they are used
	if srcInfo.DatabaseDesired != DatabaseKindPostgres && srcInfo.DatabaseDesired != DatabaseKindMySQL && !srcInfo.RedisDesired {
		srcInfo.SkipDatabase = true
	}

	var stage dockerfileStage
	dockerfilePath := filepath.Join(sourceDir, "Dockerfile")
	if dockerfile, err := os.ReadFile(dockerfilePath); err == nil {
		srcInfo.DockerfilePath = dockerfilePath
		stage = scanDockerfileStage(dockerfile, config)
		srcInfo.Port = stage.port
		if !config.CopiedConfig {
			srcInfo.Volumes = stage.mounts()
		}
	}

	// While redundant and requires dual matenance, it has been a point of
	// confusion for many when the framework detected is listed as "NodeJS"
	// See flyapps/dockerfile-node for the actual framework detction.
	// Also change PlatformMap in core.go if this list ever changes.
	if (deps["astro"] != nil) && (deps["@astrojs/node"] != nil) {
		srcInfo.Family = "Astro with SSR"
		srcInfo.Port = 4321
	} else if deps["astro"] != nil {
		srcInfo.Family = "Astro Static Site"
		srcInfo.Port = 80
	} else if deps["@adonisjs/core"] != nil {
		srcInfo.Family = "AdonisJS"
	} else if deps["gatsby"] != nil {
		srcInfo.Family = "Gatsby"
		srcInfo.Port = 8080
	} else if startScript, ok := scripts["start"].(string); ok && strings.Contains(startScript, "meteor") {
		srcInfo.Family = "Meteor"
		// Route to the same port we tell Meteor to listen on.
		srcInfo.Port = cmp.Or(config.ExistingPort, 3000)
		srcInfo.Env = map[string]string{
			"PORT":     strconv.Itoa(srcInfo.Port),
			"ROOT_URL": "APP_URL",
		}
	} else if deps["@nestjs/core"] != nil {
		srcInfo.Family = "NestJS"
	} else if deps["next"] != nil {
		srcInfo.Family = "Next.js"
	} else if deps["nust"] != nil {
		srcInfo.Family = "Nust"
	} else if devdeps["nuxt"] != nil || deps["nuxt"] != nil {
		srcInfo.Family = "Nuxt"
	} else if checksPass(sourceDir, fileExists("shopify.app.toml")) {
		srcInfo.Family = "Shopify"
	} else if deps["remix"] != nil || deps["@remix-run/node"] != nil {
		srcInfo.Family = "Remix"
	} else if devdeps["@sveltejs/kit"] != nil {
		srcInfo.Family = "SvelteKit"
	} else if scripts["dev"] == "vite" {
		srcInfo.Family = "Vite"
		srcInfo.Port = 80
	}

	// SvelteKit starts its adapter-node build on 3000, even if a stray server.js specifies another port.
	if srcInfo.Port == 0 && starter != svelteKitStarter {
		if detectedPort := detectPortFromSource(); detectedPort != 0 {
			srcInfo.Port = detectedPort
		}
	}

	srcInfo.Port = cmp.Or(srcInfo.Port, config.ExistingPort, stage.fallbackPort, 3000)

	return srcInfo, nil
}

// A pnpm workspace member can share the root lockfile. Use its own
// packageManager declaration only when no local lockfile takes precedence.
func useDeclaredPNPM(pkg map[string]any) bool {
	manager, _ := pkg["packageManager"].(string)
	version, ok := strings.CutPrefix(manager, "pnpm@")
	if !ok {
		return false
	}
	_, err := semver.Parse(version)

	return err == nil && !absFileExists("package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "bun.lock")
}

func hasWorkspaceDependency(pkg map[string]any) bool {
	for _, field := range []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"} {
		deps, _ := pkg[field].(map[string]any)
		for _, dep := range deps {
			if spec, ok := dep.(string); ok && strings.HasPrefix(spec, "workspace:") {
				return true
			}
		}
	}

	return false
}

func JsFrameworkCallback(appName string, srcInfo *SourceInfo, plan *plan.LaunchPlan, flags []string) error {
	// create temporary fly.toml for merge purposes
	flyToml := "fly.toml"
	_, err := os.Stat(flyToml)
	if os.IsNotExist(err) {
		// create a fly.toml consisting only of an app name
		contents := fmt.Sprintf("app = \"%s\"\n", appName)
		err := os.WriteFile(flyToml, []byte(contents), 0644)
		if err != nil {
			log.Fatal(err)
		}

		// inform caller of the presence of this file
		srcInfo.MergeConfig = &MergeConfigStruct{
			Name:      flyToml,
			Temporary: true,
		}
	}

	// add litestream if object storage is present and database is sqlite3
	if plan.ObjectStorage.Provider() != nil && srcInfo.DatabaseDesired == DatabaseKindSqlite {
		flags = append(flags, "--litestream")
	}

	// run dockerfile-node if Dockerfile doesn't already exist, or there is a database to be set up
	_, err = os.Stat("Dockerfile")
	newDockerfile := errors.Is(err, fs.ErrNotExist)
	if newDockerfile || srcInfo.DatabaseDesired == DatabaseKindSqlite || srcInfo.DatabaseDesired == DatabaseKindPostgres {
		var args []string

		// add --skip flag if Dockerfile already exists
		if err == nil {
			flags = append([]string{"--skip"}, flags...)
		}

		// A clean checkout runs the generator with npx regardless of the
		// package manager the app uses.
		bunLock := absFileExists("bun.lockb")
		usesPNPM := !bunLock && (absFileExists("pnpm-lock.yaml") || useDeclaredPNPM(packageJson))
		_, err = os.Stat("node_modules")
		switch {
		case errors.Is(err, fs.ErrNotExist):
			args = []string{"npx", "--yes"}
		case bunLock:
			args = []string{"bun", "add", "-d"}
		case usesPNPM:
			args = []string{"pnpm", "add", "-D"}
			if absFileExists("pnpm-workspace.yaml") {
				args = []string{"pnpm", "add", "-w", "-D"}
			}
		case absFileExists("yarn.lock"):
			args = []string{"yarn", "add", "--dev"}
		default:
			args = []string{"npm", "install", "--save-dev"}
		}

		deps, _ := packageJson["dependencies"].(map[string]any)
		devDeps, _ := packageJson["devDependencies"].(map[string]any)
		declared, _ := deps[nodeGenerator].(string)
		if declared == "" {
			declared, _ = devDeps[nodeGenerator].(string)
		}

		spec := latestNodeGenerator
		if srcInfo.Runtime.Language == "node" {
			// Use the checked version for both install and npx. npm can
			// omit devDependencies even when the install succeeds.
			spec, err = checkNodeGenerator(args[0], srcInfo.Runtime.Version, declared)
			if err != nil {
				return err
			}
		}

		// install/run command
		if declared == "" || args[0] == "npx" {
			args = append(args, spec)
			if args[0] == "npx" {
				args = append(args, flags...)
			}
			fmt.Printf("installing: %s\n", strings.Join(args[:], " "))
			cmd := exec.Command(args[0], args[1:]...)

			if err := runGenerator(cmd, !srcInfo.NonInteractive); err != nil {
				var exitError *exec.ExitError
				if args[0] == "npx" && errors.As(err, &exitError) && exitError.ExitCode() == 42 {
					// generator exited with code 42, which means existing
					// Dockerfile contains errors which will prevent deployment.
					srcInfo.SkipDeploy = true
					srcInfo.DeployDocs = "Correct the errors and run 'fly deploy' to deploy your app."
					fmt.Println()
				} else {
					return nodeGeneratorError(err, "failed to install @flydotio/dockerfile")
				}
			}
		}

		// run the package if we haven't already
		if args[0] != "npx" {
			// determine whether we need bunx or npx
			var xcmd string

			if args[0] == "bun" {
				xcmd = "bunx"
				args = []string{"dockerfile"}
			} else {
				xcmd = "npx"
				args = []string{spec}
			}

			// find npx/bunx in path
			xcmdpath, err := exec.LookPath(xcmd)
			if err != nil && !errors.Is(err, exec.ErrDot) {
				if xcmd != "bunx" {
					return fmt.Errorf("failure finding %s executable in PATH", xcmd)
				} else {
					// switch to "bun x" if bunx is not found.
					// see: https://github.com/oven-sh/bun/issues/2786
					xcmd = "bun"
					xcmdpath, err = exec.LookPath("bun")
					if err != nil && !errors.Is(err, exec.ErrDot) {
						return fmt.Errorf("failure finding %s executable in PATH", xcmd)
					}
					args = append([]string{"x"}, args...)
				}
			}

			// resolve to absolute path, see: https://tip.golang.org/doc/go1.19#os-exec-path
			xcmdpath, err = filepath.Abs(xcmdpath)
			if err != nil {
				return fmt.Errorf("failure finding %s executable in PATH", xcmd)
			}

			// add additional flags from launch command
			if len(flags) > 0 {
				args = append(args, flags...)
			}

			// execute (via npx, bunx, or bun x) the docker module
			cmd := exec.Command(xcmdpath, args...)

			if err := runGenerator(cmd, !srcInfo.NonInteractive); err != nil {
				var exitError *exec.ExitError
				if errors.As(err, &exitError) && exitError.ExitCode() == 42 {
					// generator exited with code 42, which means existing
					// Dockerfile contains errors which will prevent deployment.
					srcInfo.SkipDeploy = true
					srcInfo.DeployDocs = "Correct the errors and run 'fly deploy' to deploy your app.\n"
					fmt.Println()
				} else {
					return nodeGeneratorError(err, "failed to generate Dockerfile")
				}
			}
		}

		// Even a local lockfile can link to packages outside the build context.
		if newDockerfile && usesPNPM && !srcInfo.SkipDeploy && hasWorkspaceDependency(packageJson) {
			srcInfo.Notice = "This app uses workspace: dependencies. Check that the Dockerfile installs them with pnpm and includes the required workspace packages."
			srcInfo.DeployFromWorkspaceRoot = true
			srcInfo.DeployDocs = "Run 'fly deploy' from the workspace root with --config and --dockerfile pointing to this app's files."
		}
	}

	// read dockerfile
	dockerfile, err := os.ReadFile("Dockerfile")
	if err != nil {
		return err
	}

	// extract family
	family := "NodeJS"
	re := regexp.MustCompile(`(?m)^LABEL\s+fly_launch_runtime="(?P<family>.+?)"`)
	m := re.FindStringSubmatch(string(dockerfile))

	for i, name := range re.SubexpNames() {
		if len(m) > 0 && name == "family" {
			family = m[i]
		}
	}
	srcInfo.Family = family

	// provide some advice
	if srcInfo.DeployDocs == "" {
		srcInfo.DeployDocs = fmt.Sprintf(`
If you need custom packages installed, or have problems with your deployment
build, you may need to edit the Dockerfile for app-specific changes. If you
need help, please post on https://community.fly.io.

Now: run 'fly deploy' to deploy your %s app.
`, srcInfo.Family)
	}

	return nil
}
