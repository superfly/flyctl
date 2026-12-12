package config

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/projectfile"
)

func ParseConfig(config *fly.MachineConfig, mc string) error {
	// The CLI may explicitly select a JSON file outside the working directory.
	if !strings.HasPrefix(mc, "{") && strings.HasSuffix(mc, ".json") {
		return ParseProjectConfig(config, filepath.Dir(mc), filepath.Base(mc))
	}

	return ParseProjectConfig(config, ".", mc)
}

// ParseProjectConfig reads Machine JSON and its local files under the directory containing fly.toml.
func ParseProjectConfig(config *fly.MachineConfig, root, mc string) error {
	base := "."
	var buf []byte
	switch {
	case strings.HasPrefix(mc, "{"):
		buf = []byte(mc)
	case strings.HasSuffix(mc, ".json"):
		base = filepath.Dir(mc)
		var err error
		buf, err = projectfile.Read(root, ".", mc)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid machine config source: %q", mc)
	}

	if err := json.Unmarshal(buf, config); err != nil {
		return fmt.Errorf("invalid machine config %q: %w", mc, err)
	}

	return readLocalFiles(config, buf, root, base)
}

// Unmarshalling onto an existing Machine reuses slice elements. Decode file
// sources separately so an old raw_value cannot hide a new local_path.
func readLocalFiles(config *fly.MachineConfig, buf []byte, root, base string) error {
	if len(config.Files) == 0 && len(config.Containers) == 0 {
		return nil
	}

	type localFile struct {
		fly.File
		LocalPath string `json:"local_path"`
	}
	var source struct {
		Files      []localFile `json:"files"`
		Containers []struct {
			Files []localFile `json:"files"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(buf, &source); err != nil {
		return fmt.Errorf("invalid machine files: %w", err)
	}

	apply := func(files []*fly.File, sources []localFile) error {
		if len(files) != len(sources) {
			return fmt.Errorf("inconsistent machine file list")
		}
		for i, src := range sources {
			if src.LocalPath != "" && src.RawValue == nil && src.SecretName == nil {
				content, err := projectfile.Read(root, base, src.LocalPath)
				if err != nil {
					return fmt.Errorf("failed to read file at %s: %w", src.LocalPath, err)
				}
				src.RawValue = new(base64.StdEncoding.EncodeToString(content))
			}
			files[i] = &src.File
		}

		return nil
	}

	if len(source.Files) > 0 {
		if err := apply(config.Files, source.Files); err != nil {
			return err
		}
	}
	for i, container := range source.Containers {
		if len(container.Files) > 0 {
			if i >= len(config.Containers) || config.Containers[i] == nil {
				return fmt.Errorf("missing container for machine files")
			}
			if err := apply(config.Containers[i].Files, container.Files); err != nil {
				return err
			}
		}
	}

	return nil
}
