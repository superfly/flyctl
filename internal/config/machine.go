package config

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/projectfile"
)

func ParseConfig(config *fly.MachineConfig, mc string, overrides ...*fly.File) error {
	return parseMachineConfig(config, ".", mc, overrides, true)
}

// ParseProjectConfig confines both the JSON path and local_path to the deployment directory.
func ParseProjectConfig(config *fly.MachineConfig, root, mc string, overrides ...*fly.File) error {
	return parseMachineConfig(config, root, mc, overrides, false)
}

func parseMachineConfig(config *fly.MachineConfig, root, mc string, overrides []*fly.File, cli bool) error {
	var buf []byte
	switch {
	case strings.HasPrefix(mc, "{"):
		buf = []byte(mc)
	case strings.HasSuffix(mc, ".json"):
		var err error
		if cli {
			// Only the JSON file itself was explicitly selected by --machine-config.
			buf, err = projectfile.ReadExplicitConfig(mc)
		} else {
			buf, err = projectfile.ReadConfig(root, mc)
		}
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid machine config source: %q", mc)
	}

	return decodeMachineConfig(config, buf, root, overrides, cli)
}

// matchEntries keeps settings with named entries across reorders. An omitted
// name edits the entry at that position. Only infer a rename for a partial
// update with exactly one unmatched pair and no change in list length.
func matchEntries[T any](old []*T, key func(*T) string, count int, name func(int) string, partial bool) []*T {
	remaining := make(map[string]*T, len(old))
	for _, item := range old {
		if item != nil {
			remaining[key(item)] = item
		}
	}
	matches := make([]*T, count)
	canRename := partial && len(old) == count && len(remaining) == count
	unmatched := -1
	for i := range matches {
		k := name(i)
		if k == "" && i < len(old) && old[i] != nil {
			k = key(old[i])
		}
		item, found := remaining[k]
		if item == nil {
			// A repeated name or multiple new names make the mapping ambiguous.
			if found || unmatched >= 0 {
				canRename = false
			}
			unmatched = i
		}
		matches[i] = item
		remaining[k] = nil
	}
	if canRename && unmatched >= 0 {
		for _, item := range remaining {
			if item != nil {
				matches[unmatched] = item
			}
		}
	}

	return matches
}

func decodeMachineConfig(config *fly.MachineConfig, buf []byte, root string, overrides []*fly.File, partial bool) error {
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
	prepare := func(files []*fly.File, sources []localFile, replacements []*fly.File) []*fly.File {
		if len(sources) == 0 {
			return files
		}
		previous := matchEntries(files, func(f *fly.File) string { return f.GuestPath },
			len(sources), func(i int) string { return sources[i].GuestPath }, partial)
		next := make([]*fly.File, len(sources))
		for i, src := range sources {
			file := &fly.File{GuestPath: src.GuestPath}
			old := previous[i]
			if old != nil {
				file.Mode = old.Mode
				if src.LocalPath == "" && src.RawValue == nil && src.SecretName == nil && src.ImageConfig == nil {
					*file = *old
				}
				file.GuestPath = src.GuestPath
				if file.GuestPath == "" {
					file.GuestPath = old.GuestPath
				}
			}
			if src.LocalPath != "" && src.RawValue == nil && src.SecretName == nil &&
				!slices.ContainsFunc(replacements, func(f *fly.File) bool { return f.GuestPath == file.GuestPath }) {
				reads = append(reads, localRead{file, src.LocalPath})
			}
			next[i] = file
		}

		return next
	}

	config.Files = prepare(config.Files, source.Files, overrides)
	if len(source.Containers) > 0 {
		previous := matchEntries(config.Containers, func(c *fly.ContainerConfig) string { return c.Name },
			len(source.Containers), func(i int) string { return source.Containers[i].Name }, partial)
		containers := make([]*fly.ContainerConfig, len(source.Containers))
		for i, c := range source.Containers {
			old := previous[i]
			container := &fly.ContainerConfig{}
			if old != nil {
				*container = *old
			}
			// A deploy declares the complete set of container files. Only
			// machine updates inherit omitted fields from a previous entry.
			if !partial && len(c.Files) > 0 {
				container.Files = nil
			}
			// --file-local targets Machine files, not files within a container.
			container.Files = prepare(container.Files, c.Files, nil)
			containers[i] = container
		}
		config.Containers = containers
	}

	if err := json.Unmarshal(buf, config); err != nil {
		return fmt.Errorf("invalid machine config: %w", err)
	}
	// Apply local contents last, including when JSON specifies raw_value:null.
	for _, read := range reads {
		content, err := projectfile.Read(root, ".", read.path)
		if err != nil {
			return fmt.Errorf("failed to read file at %s: %w", read.path, err)
		}
		read.file.RawValue = new(base64.StdEncoding.EncodeToString(content))
	}

	return nil
}
