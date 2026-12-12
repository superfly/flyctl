package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/superfly/flyctl/internal/filemu"
)

func installReleaseArchive(ctx context.Context, archive []byte, assetName string) error {
	if !strings.HasSuffix(assetName, ".zip") {
		return fmt.Errorf("unsupported flyctl release archive %q", assetName)
	}
	files, err := extractZipFiles(archive, "flyctl.exe", "wintun.dll")
	if err != nil {
		return fmt.Errorf("extracting flyctl release: %w", err)
	}
	installDir, err := flyctlInstallDir()
	if err != nil {
		return err
	}

	return installWindowsReleaseFiles(ctx, filepath.Join(installDir, "bin"), files["flyctl.exe"], files["wintun.dll"])
}

func installWindowsReleaseFiles(ctx context.Context, dir string, binary, wintun []byte) (err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files := []struct {
		path string
		data []byte
	}{
		{filepath.Join(dir, "flyctl.exe"), binary},
		{filepath.Join(dir, "fly.exe"), binary},
		{filepath.Join(dir, "wintun.dll"), wintun},
	}
	var temps []string
	defer func() {
		for _, temp := range temps {
			_ = os.Remove(temp)
		}
	}()
	for _, file := range files {
		temp, err := writeUpgradeTemp(dir, filepath.Base(file.path), bytes.NewReader(file.data))
		if err != nil {
			return err
		}
		temps = append(temps, temp)
	}

	// The backup names are shared. Keep the lock until rollback or cleanup completes.
	unlock, err := filemu.Lock(ctx, filepath.Join(dir, ".flyctl-update.lock"))
	if err != nil {
		return fmt.Errorf("locking flyctl installation: %w", err)
	}
	defer unlock()

	moved := make([]bool, len(files))
	installed := make([]bool, len(files))
	defer func() {
		if err == nil {
			return
		}
		for i := len(files) - 1; i >= 0; i-- {
			if installed[i] {
				_ = os.Remove(files[i].path)
			}
			if moved[i] {
				if restoreErr := os.Rename(files[i].path+".old", files[i].path); restoreErr != nil {
					err = errors.Join(err, fmt.Errorf("restoring flyctl installation: %w", restoreErr))
				}
			}
		}
	}()

	for i, file := range files {
		// Rename replaces an old backup only if the live file exists. If a
		// previous updater exited mid-swap, keep its backup for rollback.
		backup := file.path + ".old"
		if renameErr := os.Rename(file.path, backup); renameErr == nil {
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
		if err = os.Rename(temps[i], file.path); err != nil {
			return err
		}
		installed[i] = true
	}
	for i, file := range files {
		if moved[i] {
			_ = os.Remove(file.path + ".old")
		}
	}

	return nil
}
