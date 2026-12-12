package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/superfly/flyctl/internal/flyerr"
)

const nodeGenerator = "@flydotio/dockerfile"
const latestNodeGenerator = nodeGenerator + "@latest"

type generatorManifest struct {
	Version string
	Engines struct {
		Node string
	}
}

func installedGeneratorManifest() ([]byte, error) {
	// npm workspaces can hoist the generator into an ancestor's node_modules.
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for {
		data, err := os.ReadFile(filepath.Join(dir, "node_modules", nodeGenerator, "package.json"))
		if !errors.Is(err, os.ErrNotExist) {
			return data, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, os.ErrNotExist
		}
		dir = parent
	}
}

// Resolve the version through the package manager that will install it, so
// scoped registries and project configuration participate in the lookup.
func registryGeneratorManifest(manager, spec string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if manager == "npx" {
		manager = "npm"
	}
	query := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, manager, args...)
		// Even a version query can make Corepack add packageManager to package.json.
		cmd.Env = append(os.Environ(), "COREPACK_ENABLE_AUTO_PIN=0")
		cmd.WaitDelay = 5 * time.Second
		return cmd.Output()
	}
	if manager != "yarn" {
		return query("view", spec, "--json")
	}
	version, err := query("--version")
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(strings.TrimSpace(string(version)), "1.") {
		return query("npm", "info", spec, "--fields", "version,engines", "--json")
	}

	// Classic treats an explicit @latest as a literal version.
	out, err := query("info", nodeGenerator, "--json")
	if err != nil {
		return nil, err
	}
	var entry struct {
		Type string
		Data json.RawMessage
	}
	// Yarn Classic emits newline-delimited events.
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		if err := dec.Decode(&entry); err != nil {
			return nil, err
		}
		if entry.Type == "inspect" {
			return entry.Data, nil
		}
	}

	return nil, fmt.Errorf("yarn returned no generator metadata")
}

func checkNodeGenerator(manager, nodeVersion, declared string) (string, error) {
	var data []byte
	var err error
	local := declared != ""
	if local {
		data, err = installedGeneratorManifest()
		if errors.Is(err, os.ErrNotExist) {
			// An exact pin can be run directly by npx. A range may lock a
			// different version, so let the project restore its dependencies.
			if _, err := semver.StrictNewVersion(declared); err != nil {
				return "", fmt.Errorf("%s is declared but missing: install your project's dependencies before running fly launch", nodeGenerator)
			}
			local = false
			data, err = registryGeneratorManifest("npx", nodeGenerator+"@"+declared)
		}
	} else {
		data, err = registryGeneratorManifest(manager, latestNodeGenerator)
	}
	if err != nil {
		return "", fmt.Errorf("could not check %s prerequisites: verify your package manager and registry access: %w", nodeGenerator, err)
	}
	var manifest generatorManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", fmt.Errorf("invalid %s package metadata: %w", nodeGenerator, err)
	}
	if _, err := semver.StrictNewVersion(manifest.Version); err != nil {
		return "", fmt.Errorf("invalid %s package version: %w", nodeGenerator, err)
	}
	if !local && declared != "" && manifest.Version != declared {
		return "", fmt.Errorf("could not resolve the pinned version of %s", nodeGenerator)
	}
	spec := nodeGenerator + "@" + manifest.Version
	if manifest.Engines.Node != "" {
		constraint, err := semver.NewConstraint(manifest.Engines.Node)
		if err != nil {
			return "", fmt.Errorf("invalid Node engine requirement in %s", nodeGenerator)
		}
		// npm checks engines with includePrerelease enabled.
		constraint.IncludePrerelease = true
		version, err := semver.StrictNewVersion(nodeVersion)
		if err != nil || !constraint.Check(version) {
			return "", flyerr.WithSuggestion(errors.New("the Dockerfile generator requires a different Node.js version"), nodeAdvice(manifest.Engines.Node))
		}
	}

	if local && manager != "npx" {
		return nodeGenerator, nil
	}

	return spec, nil
}

func nodeAdvice(required string) string {
	return fmt.Sprintf("Use a host Node.js version matching %q and rerun 'fly launch', or configure the app and run 'fly deploy' with an existing Dockerfile.", required)
}

// npm validates the whole dependency tree before installing it. The project
// or a dependency can require a different Node version than the generator.
// The five-line stderr tail can omit EBADENGINE and the package name can be
// undefined. Only diagnose a Node-only refusal, never an engine warning.
var npmRequired = regexp.MustCompile(`(?m)^npm (?:error|ERR!) notsup Required: (\{[^\r\n]*\})\r?$`)

func nodeGeneratorError(err error, message string) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && strings.Contains(err.Error(), "notsup Not compatible with your version of node/npm:") {
		match := npmRequired.FindStringSubmatch(err.Error())
		var engines map[string]string
		if match != nil && json.Unmarshal([]byte(match[1]), &engines) == nil && len(engines) == 1 && engines["node"] != "" {
			// npm has already printed its full diagnostic locally. Keep
			// machine-specific details out of the error recorded in traces.
			return flyerr.WithSuggestion(fmt.Errorf("npm rejected the host Node.js version: %w", exit), nodeAdvice(engines["node"]))
		}
	}

	return fmt.Errorf("%s: %w", message, err)
}
