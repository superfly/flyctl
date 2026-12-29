package sprites

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/pflag"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
)

// spriteFileName is the per-directory file that records the active sprite. The
// format is shared with the standalone sprite CLI so that a directory set up
// with either tool works with both.
const spriteFileName = ".sprite"

type spriteFile struct {
	Organization string `json:"organization"`
	Sprite       string `json:"sprite"`
}

// spriteFilePath returns the file to read in dir, or "" when there is none.
// .sprite may be a directory, in which case the selection lives in
// .sprite/selected.
func spriteFilePath(dir string) string {
	path := filepath.Join(dir, spriteFileName)

	info, err := os.Stat(path)
	if err != nil {
		return ""
	}

	if !info.IsDir() {
		return path
	}

	selected := filepath.Join(path, "selected")
	if _, err := os.Stat(selected); err != nil {
		return ""
	}

	return selected
}

// readSpriteFile looks for a .sprite file in dir and each of its parents. It
// returns nil when no file is found.
func readSpriteFile(dir string) (*spriteFile, string, error) {
	for {
		if path := spriteFilePath(dir); path != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, "", fmt.Errorf("failed to read %s: %w", path, err)
			}

			var sf spriteFile
			if err := json.Unmarshal(data, &sf); err != nil {
				return nil, "", fmt.Errorf("failed to parse %s: %w", path, err)
			}

			return &sf, path, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, "", nil
		}

		dir = parent
	}
}

// spriteFileWritePath returns where the selection is written in dir.
func spriteFileWritePath(dir string) string {
	path := filepath.Join(dir, spriteFileName)
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return filepath.Join(path, "selected")
	}

	return path
}

func writeSpriteFile(dir, org, sprite string) error {
	data, err := json.MarshalIndent(spriteFile{Organization: org, Sprite: sprite}, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(spriteFileWritePath(dir), data, 0o644)
}

func removeSpriteFile(dir string) error {
	return os.Remove(spriteFileWritePath(dir))
}

// spriteFileOrg returns the .sprite file's organization when the file will
// supply the sprite of a command that acts on one, and --org was not passed.
// Like an app's fly.toml, the file then decides the organization ahead of
// FLY_ORG. Commands that act on the whole organization, such as list and
// create, and commands that name their sprite, keep FLY_ORG.
func spriteFileOrg(ctx context.Context, sf *spriteFile) string {
	if sf == nil || sf.Organization == "" || sf.Sprite == "" || flag.GetString(ctx, flagnames.Org) != "" {
		return ""
	}

	if !spriteFromFile(ctx) {
		return ""
	}

	return sf.Organization
}

// spriteFileOrgConflict fails when --org names another organization than the
// .sprite file that would supply the command's sprite. A command whose sprite
// is optional, like api, just goes without the file's.
func spriteFileOrgConflict(ctx context.Context, sf *spriteFile, org string) error {
	explicit := flag.GetString(ctx, flagnames.Org)
	if sf == nil || sf.Organization == "" || sf.Sprite == "" || explicit == "" || org == "" || sf.Organization == org {
		return nil
	}

	if !spriteFromFile(ctx) || spriteArgsMode(ctx) == spriteArgsOptional {
		return nil
	}

	return flyerr.WithSuggestion(
		fmt.Errorf("the .sprite file names sprite %s in organization %s, but --org %s was passed",
			sf.Sprite, sf.Organization, explicit),
		"Drop --org to use the file's sprite, or pass --sprite to name a sprite in "+org+".",
	)
}

// spriteArgsMode is how the command's arguments name its sprite (see
// setSpriteArgs), or "" for a command without --sprite or the annotation.
func spriteArgsMode(ctx context.Context) string {
	fs := flag.FromContext(ctx)
	if fs == nil {
		return ""
	}

	f := fs.Lookup(spriteFlagName)
	if f == nil {
		return ""
	}

	if v := f.Annotations[spriteArgsAnnotation]; len(v) > 0 {
		return v[0]
	}

	return ""
}

// namingArgs returns the arguments that can name a sprite. For a command
// that takes a command to run after "--", those are the ones before it.
// Elsewhere "--" only lets an argument start with "-", and every argument
// counts.
func namingArgs(fs *pflag.FlagSet) []string {
	args := fs.Args()

	f := fs.Lookup(spriteFlagName)
	if f == nil || len(f.Annotations[commandAfterDashAnnotation]) == 0 {
		return args
	}

	if n := fs.ArgsLenAtDash(); n >= 0 && n <= len(args) {
		return args[:n]
	}

	return args
}

// spriteFromFile reports whether a command acts on one sprite and would take
// it from the .sprite file: neither --sprite nor its arguments name one.
func spriteFromFile(ctx context.Context) bool {
	fs := flag.FromContext(ctx)
	if fs == nil {
		return false
	}

	// Commands that cover the whole organization hide --sprite.
	f := fs.Lookup(spriteFlagName)
	if f == nil || f.Hidden || f.Value.String() != "" {
		return false
	}

	args := namingArgs(fs)

	switch spriteArgsMode(ctx) {
	case spriteArgsNew:
		return false
	case spriteArgsName:
		return len(args) == 0
	case spriteArgsBeforeLast:
		return len(args) < 2
	case spriteArgsPath:
		for _, arg := range args {
			if _, ok := inlineSprite(arg); ok {
				return false
			}
		}

		return true
	default:
		return true
	}
}
