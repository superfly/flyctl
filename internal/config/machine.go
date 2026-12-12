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

	return decodeMachineConfig(config, buf, root, base)
}

func decodeMachineConfig(config *fly.MachineConfig, buf []byte, root, base string) error {
	type localFile struct {
		fly.File
		LocalPath string `json:"local_path"`
	}
	var source struct {
		Files      []localFile `json:"files"`
		Containers []struct {
			Name  string      `json:"name"`
			Files []localFile `json:"files"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(buf, &source); err != nil {
		return fmt.Errorf("invalid machine files: %w", err)
	}

	// JSON reuses slice elements by index. Match partial updates by guest
	// path, and clear the old source when the update supplies a new one.
	type localRead struct {
		file *fly.File
		path string
	}
	var reads []localRead
	prepare := func(files []*fly.File, sources []localFile) []*fly.File {
		if len(sources) == 0 {
			return files
		}
		previous := make(map[string]*fly.File, len(files))
		for _, f := range files {
			if f != nil {
				previous[f.GuestPath] = f
			}
		}
		next := make([]*fly.File, len(sources))
		for i, src := range sources {
			file := &fly.File{}
			if old := previous[src.GuestPath]; old != nil {
				file.Mode = old.Mode
				if src.LocalPath == "" && src.RawValue == nil && src.SecretName == nil && src.ImageConfig == nil {
					*file = *old
				}
			}
			if src.LocalPath != "" && src.RawValue == nil && src.SecretName == nil {
				reads = append(reads, localRead{file, src.LocalPath})
			}
			next[i] = file
		}

		return next
	}

	config.Files = prepare(config.Files, source.Files)
	if len(source.Containers) > 0 {
		byName := make(map[string]*fly.ContainerConfig, len(config.Containers))
		for _, c := range config.Containers {
			if c != nil {
				byName[c.Name] = c
			}
		}
		containers := make([]*fly.ContainerConfig, len(source.Containers))
		for i, c := range source.Containers {
			old := byName[c.Name]
			if c.Name == "" && i < len(config.Containers) {
				old = config.Containers[i]
			}
			container := &fly.ContainerConfig{}
			if old != nil {
				*container = *old
			}
			container.Files = prepare(container.Files, c.Files)
			containers[i] = container
		}
		config.Containers = containers
	}

	if err := json.Unmarshal(buf, config); err != nil {
		return fmt.Errorf("invalid machine config: %w", err)
	}
	// Apply local contents last, including when JSON specifies raw_value:null.
	for _, read := range reads {
		content, err := projectfile.Read(root, base, read.path)
		if err != nil {
			return fmt.Errorf("failed to read file at %s: %w", read.path, err)
		}
		read.file.RawValue = new(base64.StdEncoding.EncodeToString(content))
	}

	return nil
}
