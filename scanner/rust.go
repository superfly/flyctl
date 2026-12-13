package scanner

import (
	"fmt"

	"github.com/superfly/flyctl/internal/flyerr"
)

func configureRust(sourceDir string, _ *ScannerConfig) (*SourceInfo, error) {
	if !checksPass(sourceDir, fileExists("Cargo.toml", "Cargo.lock")) {
		return nil, nil
	}

	cargoData, err := readTomlFile("Cargo.toml")
	if err != nil {
		return nil, err
	}

	// Cargo.toml may not contain a "dependencies" section, so we don't return an error if it's missing.
	deps, _ := cargoData["dependencies"].(map[string]any)
	family := "Rust"
	env := map[string]string{
		"PORT": "8080",
	}

	if _, ok := deps["rocket"]; ok {
		family = "Rocket"
		env["ROCKET_PORT"] = "8080"
		env["ROCKET_ADDRESS"] = "0.0.0.0"
	} else if _, ok := deps["actix-web"]; ok {
		family = "Actix Web"
	} else if _, ok := deps["warp"]; ok {
		family = "Warp"
	} else if _, ok := deps["axum"]; ok {
		family = "Axum"
	} else if _, ok := deps["poem"]; ok {
		family = "Poem"
	}

	pkg, ok := cargoData["package"].(map[string]any)
	if !ok {
		err := fmt.Errorf("file Cargo.toml does not contain a valid package section")
		if _, workspace := cargoData["workspace"]; workspace {
			// A workspace root names its crates but isn't one itself.
			return nil, flyerr.WithSuggestion(err, "This Cargo.toml is a workspace, and fly launch can't tell which of its crates to deploy. Add a Dockerfile that builds the one you want, then run 'fly launch' again.")
		}

		return nil, err
	}

	vars := make(map[string]any)
	vars["appName"], ok = pkg["name"].(string)
	if !ok {
		return nil, fmt.Errorf("file Cargo.toml does not contain a valid package name")
	}

	s := &SourceInfo{
		Files:        templatesExecute("templates/rust", vars),
		Family:       family,
		Port:         8080,
		Env:          env,
		SkipDatabase: true,
	}

	return s, nil
}
