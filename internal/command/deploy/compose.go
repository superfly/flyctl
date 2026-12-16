package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/containerconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/projectfile"
	"github.com/superfly/flyctl/internal/state"
)

type composeSource struct {
	image      string
	contextDir string
	dockerfile string
	args       map[string]string
	target     string
}

// Only replace implicit Dockerfile discovery. Explicit Fly image and build
// strategies still supply the deployment image, including for a Compose build.
func selectComposeSource(ctx context.Context, cfg *appconfig.Config) (composeSource, error) {
	b := cfg.Build
	if b == nil || b.Compose == nil || b.Image != "" || b.Dockerfile != "" ||
		b.Builder != "" || len(b.Buildpacks) != 0 || b.Builtin != "" ||
		flag.GetString(ctx, "image") != "" || flag.GetString(ctx, "dockerfile") != "" || flag.GetBool(ctx, "nixpacks") {
		return composeSource{}, nil
	}
	if cfg.IsStoredRelease() {
		return composeSource{}, fmt.Errorf("stored release cannot load Compose files. Deploy with a local fly.toml")
	}
	path := cfg.DetectComposeFile()
	if path == "" {
		return composeSource{}, fmt.Errorf("no Compose file found for [build.compose]")
	}
	project := projectfile.WorkingDirectory(state.WorkingDirectory(ctx))
	doc, err := containerconfig.ReadComposeFile(project, path)
	if err != nil {
		return composeSource{}, err
	}
	if len(doc.Services) == 0 {
		return composeSource{}, fmt.Errorf("no services defined in compose file")
	}

	var build any
	var placeholder bool
	for name, service := range doc.Services {
		switch {
		case service.Build != nil:
			if build != nil {
				return composeSource{}, fmt.Errorf("only one service can specify build")
			}
			build = service.Build
		case service.Image == ".":
			placeholder = true
		default:
			if err := imgsrc.ValidateRemoteImageReference(service.Image); err != nil {
				return composeSource{}, fmt.Errorf("compose service %q: %w", name, err)
			}
		}
	}
	if build != nil {
		base, _ := filepath.Split(path)
		return composeBuildSource(project, base, build)
	}
	if placeholder || b.DockerBuildTarget != "" || flag.GetString(ctx, "build-target") != "" {
		return composeSource{}, nil
	}

	// A project Dockerfile may build just the image for a release command.
	// Don't silently move that command into a prebuilt service image.
	hasCommand := !flag.GetBool(ctx, "skip-release-command") &&
		((cfg.Deploy != nil && cfg.Deploy.ReleaseCommand != "") || appconfig.SeedCommandFromContext(ctx) != "")
	if hasCommand && imgsrc.ResolveDockerfile(state.WorkingDirectory(ctx)) != "" {
		return composeSource{}, nil
	}

	// The release needs one image even though each container has its own.
	// Never run commands in a service chosen just by sort order.
	primary, ok := doc.Services["app"]
	if !ok {
		if hasCommand && len(doc.Services) > 1 && !flag.GetBuildOnly(ctx) {
			return composeSource{}, fmt.Errorf("specify --image for the release command when multiple Compose services have no app service")
		}
		primary = doc.Services[slices.Min(slices.Collect(maps.Keys(doc.Services)))]
	}

	return composeSource{image: primary.Image}, nil
}

func composeBuildSource(project projectfile.Directory, base string, build any) (composeSource, error) {
	dir, file := ".", "Dockerfile"
	var explicitFile bool
	var source composeSource
	switch v := build.(type) {
	case string:
		dir = v
	case map[string]any:
		for key, value := range v {
			if key == "args" {
				args, err := composeBuildArgs(value)
				if err != nil {
					return composeSource{}, err
				}
				source.args = args

				continue
			}
			s, ok := value.(string)
			if !ok {
				return composeSource{}, fmt.Errorf("expected a string for Compose build.%s", key)
			}
			switch key {
			case "target":
				source.target = s
			case "context":
				dir = s
			case "dockerfile":
				file = s
				explicitFile = true
			default:
				return composeSource{}, fmt.Errorf("unsupported Compose build option %q", key)
			}
		}
	default:
		return composeSource{}, fmt.Errorf("expected a path or mapping for Compose build")
	}
	contextDir, err := project.BuildPath(base, dir, true)
	if err != nil {
		return composeSource{}, fmt.Errorf("Compose build context: %w", err)
	}
	dockerfile, err := project.BuildPath(contextDir, file, false)
	// Match imgsrc.ResolveDockerfile for implicit names only.
	if !explicitFile && errors.Is(err, os.ErrNotExist) {
		if lower, lowerErr := project.BuildPath(contextDir, "dockerfile", false); !errors.Is(lowerErr, os.ErrNotExist) {
			dockerfile, err = lower, lowerErr
		}
	}
	if err != nil {
		return composeSource{}, fmt.Errorf("Compose Dockerfile: %w", err)
	}

	source.contextDir = contextDir
	source.dockerfile = dockerfile

	return source, nil
}

// Compose accepts both a mapping and a list of NAME=VALUE strings.
// Leave valueless arguments unset so Dockerfile defaults still apply.
func composeBuildArgs(value any) (map[string]string, error) {
	args := make(map[string]string)
	switch v := value.(type) {
	case map[string]any:
		for name, raw := range v {
			if name == "" || strings.Contains(name, "=") {
				return nil, fmt.Errorf("invalid Compose build argument name")
			}
			switch raw.(type) {
			case nil:
				continue
			case string, bool, int, int64, uint64, float64:
				args[name] = fmt.Sprint(raw)
			default:
				return nil, fmt.Errorf("expected a scalar value for Compose build argument %q", name)
			}
		}
	case []any:
		for _, item := range v {
			entry, ok := item.(string)
			name, val, set := strings.Cut(entry, "=")
			if !ok || name == "" {
				return nil, fmt.Errorf("expected NAME or NAME=VALUE in Compose build.args")
			}
			if set {
				args[name] = val
			} else {
				delete(args, name)
			}
		}
	default:
		return nil, fmt.Errorf("expected a mapping or list for Compose build.args")
	}

	return args, nil
}
