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

// MachineOverrides describes CLI inputs that take precedence over the JSON.
type MachineOverrides struct {
	Files     []*fly.File
	Container string
	HasImage  bool
}

func ParseConfig(config *fly.MachineConfig, mc string, files ...*fly.File) error {
	return ParseConfigWithOverrides(config, mc, MachineOverrides{Files: files})
}

func ParseConfigWithOverrides(config *fly.MachineConfig, mc string, overrides MachineOverrides) error {
	return parseMachineConfig(config, projectfile.Directory{}, mc, overrides, true)
}

// ImageContainerIndex selects the image target before and after decoding a
// partial update. Prefer app, then the first container, unless explicitly named.
func ImageContainerIndex(name string, count int, nameAt func(int) string) int {
	target := name
	if target == "" {
		target = "app"
	}
	for i := range count {
		if nameAt(i) == target {
			return i
		}
	}
	if name == "" && count > 0 {
		return 0
	}

	return -1
}

// ParseProjectConfig confines both the JSON path and local_path to the deployment directory.
func ParseProjectConfig(config *fly.MachineConfig, root projectfile.Directory, mc string, overrides ...*fly.File) error {
	return parseMachineConfig(config, root, mc, MachineOverrides{Files: overrides}, false)
}

func parseMachineConfig(config *fly.MachineConfig, root projectfile.Directory, mc string, overrides MachineOverrides, cli bool) error {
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
			buf, err = root.ReadConfig(mc)
		}
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid machine config source: %q", mc)
	}

	err := decodeMachineConfig(config, buf, root, overrides, cli)
	if err != nil && !strings.HasPrefix(mc, "{") {
		return fmt.Errorf("machine config %q: %w", mc, err)
	}

	return err
}

const ambiguousRename = "ambiguous rename: make renames and list changes in separate updates"

// matchEntries keeps settings with named entries across reorders. An omitted
// name edits the entry at that position. After a reorder, infer a rename
// only when the single unmatched entry needs the old image or file source.
// Otherwise, only entries matched by name can inherit settings.
func matchEntries[T any](old []*T, key func(*T) string, count int, entry func(int) (name string, hasSource bool), partial bool) (matches []*T, ambiguous bool) {
	remaining := make(map[string]*T, len(old))
	for _, item := range old {
		if item != nil {
			remaining[key(item)] = item
		}
	}
	matches = make([]*T, count)
	unique := len(remaining) == len(old)
	moved, incompleteAppend := false, false
	unmatched, last := 0, 0
	for i := range matches {
		k, hasSource := entry(i)
		if k == "" && i < len(old) && old[i] != nil {
			k = key(old[i])
		}
		item, found := remaining[k]
		if item == nil {
			if found {
				unique = false
			}
			if i >= len(old) && !hasSource {
				incompleteAppend = true
			}
			unmatched++
			last = i
		} else if i >= len(old) || item != old[i] {
			moved = true
		}
		matches[i] = item
		remaining[k] = nil
	}
	if !partial || !unique || unmatched == 0 {
		return matches, false
	}
	if len(old) == count && unmatched == 1 {
		if _, supplied := entry(last); moved && supplied {
			return matches, true
		}
		for _, item := range remaining {
			if item != nil {
				matches[last] = item
			}
		}

		return matches, false
	}

	// Positional renames only work when named siblings stay put and
	// appended entries supply their own image or file source.
	matched := count - unmatched
	if matched < len(old) && (moved || incompleteAppend) {
		return matches, true
	}

	// CLI updates have always patched lists by position. Keep that
	// behavior for renames, but never reuse a sibling matched by name.
	for i := range min(count, len(old)) {
		if matches[i] == nil {
			matches[i] = remaining[key(old[i])]
		}
	}

	return matches, false
}

func decodeMachineConfig(config *fly.MachineConfig, buf []byte, root projectfile.Directory, overrides MachineOverrides, partial bool) error {
	type localFile struct {
		fly.File
		LocalPath string `json:"local_path"`
	}
	var source struct {
		Files      []*localFile `json:"files"`
		Containers []*struct {
			Name  string       `json:"name"`
			Image *string      `json:"image"`
			Files []*localFile `json:"files"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(buf, &source); err != nil {
		return fmt.Errorf("invalid machine config: %w", err)
	}
	// A null list element would become a nil pointer in the Machine config.
	// A null field inside an entry is still handled by the normal JSON decoder.
	if slices.Contains(source.Files, nil) {
		return fmt.Errorf("machine files cannot contain null entries")
	}
	for i, c := range source.Containers {
		if c == nil {
			return fmt.Errorf("container at index %d cannot be null", i)
		}
		if slices.Contains(c.Files, nil) {
			return fmt.Errorf("container %q files cannot contain null entries", c.Name)
		}
	}

	// JSON reuses slice elements by index. Match partial updates by guest
	// path, and clear the old source when the update supplies a new one.
	type localRead struct {
		file *fly.File
		path string
	}
	var reads []localRead
	hasSource := func(src *localFile) bool {
		return src.LocalPath != "" || src.RawValue != nil || src.SecretName != nil || src.ImageConfig != nil
	}
	prepare := func(files []*fly.File, sources []*localFile, replacements []*fly.File) ([]*fly.File, error) {
		if len(sources) == 0 {
			return files, nil
		}
		overridden := func(path string) bool {
			return slices.ContainsFunc(replacements, func(f *fly.File) bool { return f.GuestPath == path })
		}
		// Even a replacement source can inherit an omitted mode. The JSON
		// decode below applies any explicit mode, including zero.
		previous, ambiguous := matchEntries(files, func(f *fly.File) string { return f.GuestPath },
			len(sources), func(i int) (string, bool) {
				src := sources[i]
				return src.GuestPath, hasSource(src) || overridden(src.GuestPath)
			}, partial)
		next := make([]*fly.File, len(sources))
		for i, src := range sources {
			file := &fly.File{GuestPath: src.GuestPath}
			old := previous[i]
			// A new file with its own source needs no positional match.
			// Never borrow a removed file's mode when siblings have moved.
			if ambiguous && old == nil && !hasSource(src) && !overridden(src.GuestPath) {
				return nil, fmt.Errorf("machine files: %s", ambiguousRename)
			}
			if old != nil {
				file.Mode = old.Mode
				if !hasSource(src) {
					*file = *old
				}
				file.GuestPath = src.GuestPath
				if file.GuestPath == "" {
					file.GuestPath = old.GuestPath
				}
			}
			if src.LocalPath != "" && src.RawValue == nil && src.SecretName == nil &&
				!overridden(file.GuestPath) {
				reads = append(reads, localRead{file, src.LocalPath})
			}
			next[i] = file
		}

		return next, nil
	}

	files, err := prepare(config.Files, source.Files, overrides.Files)
	if err != nil {
		return err
	}
	if len(source.Containers) > 0 {
		// The CLI resolves the image after validation. Account for its target
		// now so a replacement is not mistaken for a partial rename.
		imageIndex := -1
		if overrides.HasImage {
			imageIndex = ImageContainerIndex(overrides.Container, len(source.Containers), func(i int) string {
				if source.Containers[i].Name == "" && i < len(config.Containers) && config.Containers[i] != nil {
					return config.Containers[i].Name
				}
				return source.Containers[i].Name
			})
		}
		previous, ambiguous := matchEntries(config.Containers, func(c *fly.ContainerConfig) string { return c.Name },
			len(source.Containers), func(i int) (string, bool) {
				c := source.Containers[i]
				// An explicit empty image is not a rename, but it cannot
				// satisfy an appended container's image requirement.
				supplied := c.Image != nil && (i < len(config.Containers) || *c.Image != "")
				return c.Name, i == imageIndex || supplied
			}, partial)
		containers := make([]*fly.ContainerConfig, len(source.Containers))
		for i, c := range source.Containers {
			old := previous[i]
			// A named container that stayed in place can keep its image
			// even when other containers moved or were replaced.
			hasImage := i == imageIndex || (c.Image != nil && *c.Image != "")
			if !hasImage && c.Image == nil && old != nil && i < len(config.Containers) && old == config.Containers[i] {
				hasImage = old.Image != ""
			}
			if (ambiguous && (c.Name == "" || !hasImage)) ||
				(partial && len(config.Containers) > 0 && old == nil && c.Name == "") {
				return fmt.Errorf("containers: ambiguous rename: name every container and specify images for new or moved containers, or make renames and list changes in separate updates")
			}
			if ambiguous && old == nil {
				for _, f := range c.Files {
					if f.GuestPath == "" || !hasSource(f) {
						return fmt.Errorf("container %q: give each new file a guest_path and a source or make renames and list changes in separate updates", c.Name)
					}
				}
			}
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
			container.Files, err = prepare(container.Files, c.Files, nil)
			if err != nil {
				return fmt.Errorf("container %q: %w", c.Name, err)
			}
			containers[i] = container
		}
		config.Containers = containers
	}

	config.Files = files
	if err := json.Unmarshal(buf, config); err != nil {
		return fmt.Errorf("invalid machine config: %w", err)
	}
	// Apply local contents last, including when JSON specifies raw_value:null.
	for _, read := range reads {
		content, err := root.Read(".", read.path)
		if err != nil {
			return fmt.Errorf("failed to read file at %s: %w", read.path, err)
		}
		read.file.RawValue = new(base64.StdEncoding.EncodeToString(content))
	}

	return nil
}
