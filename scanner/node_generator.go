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
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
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

// Resolve latest through the same package manager that will install it, so
// scoped registries and project configuration participate in the lookup.
func latestGeneratorManifest(manager string) ([]byte, error) {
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
		return query("view", latestNodeGenerator, "--json")
	}
	version, err := query("--version")
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(strings.TrimSpace(string(version)), "1.") {
		return query("npm", "info", latestNodeGenerator, "--fields", "version,engines", "--json")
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

func checkNodeGenerator(manager, nodeVersion string, installed bool) (string, error) {
	var data []byte
	var err error
	if installed {
		data, err = installedGeneratorManifest()
		if errors.Is(err, os.ErrNotExist) {
			// On a clean checkout the scanner runs latest directly. With
			// node_modules it expects the project's own generator.
			if manager != "npx" {
				return "", fmt.Errorf("%s is declared but missing: install your project's locked dependencies before running fly launch", nodeGenerator)
			}
			installed = false
		}
	}
	if !installed {
		data, err = latestGeneratorManifest(manager)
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
	spec := nodeGenerator + "@" + manifest.Version
	if manifest.Engines.Node != "" {
		constraint, err := semver.NewConstraint(manifest.Engines.Node)
		if err != nil {
			return "", fmt.Errorf("invalid %s Node engine requirement: %w", spec, err)
		}
		// npm checks engines with includePrerelease enabled.
		constraint.IncludePrerelease = true
		version, err := semver.StrictNewVersion(nodeVersion)
		if err != nil || !constraint.Check(version) {
			return "", fmt.Errorf("%s requires Node %s. Use a supported host Node version, or run 'fly deploy' with an existing Dockerfile after configuring the app", spec, manifest.Engines.Node)
		}
	}

	return spec, nil
}
