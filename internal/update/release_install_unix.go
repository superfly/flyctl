//go:build !windows

package update

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func installReleaseArchive(ctx context.Context, dir, stage string, archive *io.SectionReader) error {
	if err := extractTarGzipFile(ctx, archive, stage, "flyctl"); err != nil {
		return fmt.Errorf("extracting flyctl release: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	alias := filepath.Join(stage, "fly")
	if err := os.Symlink("flyctl", alias); err != nil {
		return err
	}
	if err := os.Rename(alias, filepath.Join(dir, "fly")); err != nil {
		return err
	}

	return os.Rename(filepath.Join(stage, "flyctl"), filepath.Join(dir, "flyctl"))
}
