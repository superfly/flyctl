package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/superfly/flyctl/internal/filemu"
)

func installReleaseArchive(ctx context.Context, dir, stage string, archive *io.SectionReader) error {
	if err := extractZipFiles(ctx, archive, stage, "flyctl.exe", "wintun.dll"); err != nil {
		return fmt.Errorf("extracting flyctl release: %w", err)
	}
	if err := stageWindowsAlias(ctx, stage, os.Link); err != nil {
		return fmt.Errorf("creating fly.exe: %w", err)
	}

	return installWindowsReleaseFiles(ctx, dir, stage)
}

func stageWindowsAlias(ctx context.Context, stage string, link func(string, string) error) error {
	source := filepath.Join(stage, "flyctl.exe")
	alias := filepath.Join(stage, "fly.exe")
	if err := link(source, alias); err == nil {
		return nil
	}

	// Some filesystems do not support hard links. Copy the verified binary instead.
	binary, err := os.Open(source)
	if err != nil {
		return err
	}
	defer binary.Close()

	info, err := binary.Stat()
	if err != nil {
		return err
	}

	return stageReleaseFile(ctx, alias, binary, info.Size())
}

func installWindowsReleaseFiles(ctx context.Context, dir, stage string) (err error) {
	files := []string{"flyctl.exe", "fly.exe", "wintun.dll"}
	// The backup names are shared. Keep the lock until rollback or cleanup completes.
	unlock, err := filemu.Lock(ctx, filepath.Join(dir, ".flyctl-update.lock"))
	if err != nil {
		return fmt.Errorf("locking flyctl installation: %w", err)
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	moved := make([]bool, len(files))
	installed := make([]bool, len(files))
	defer func() {
		if err == nil {
			return
		}
		for i := len(files) - 1; i >= 0; i-- {
			if installed[i] {
				_ = os.Remove(filepath.Join(dir, files[i]))
			}
			if moved[i] {
				if restoreErr := os.Rename(filepath.Join(dir, files[i])+".old", filepath.Join(dir, files[i])); restoreErr != nil {
					err = errors.Join(err, fmt.Errorf("restoring flyctl installation: %w", restoreErr))
				}
			}
		}
	}()

	for i, file := range files {
		// Rename replaces an old backup only if the live file exists. If a
		// previous updater exited mid-swap, keep its backup for rollback.
		backup := filepath.Join(dir, file) + ".old"
		if renameErr := os.Rename(filepath.Join(dir, file), backup); renameErr == nil {
			moved[i] = true
		} else if !errors.Is(renameErr, os.ErrNotExist) {
			return renameErr
		} else if info, statErr := os.Lstat(backup); statErr == nil {
			moved[i] = info.Mode().IsRegular()
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
	}
	for i, file := range files {
		if err = os.Rename(filepath.Join(stage, file), filepath.Join(dir, file)); err != nil {
			return err
		}
		installed[i] = true
	}
	for i, file := range files {
		if moved[i] {
			_ = os.Remove(filepath.Join(dir, file) + ".old")
		}
	}

	return nil
}
