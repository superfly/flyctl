//go:build !windows

package update

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func installReleaseArchive(_ context.Context, archive []byte, assetName string) error {
	if !strings.HasSuffix(assetName, ".tar.gz") {
		return fmt.Errorf("unsupported flyctl release archive %q", assetName)
	}
	binary, err := extractTarGzipFile(archive, "flyctl")
	if err != nil {
		return fmt.Errorf("extracting flyctl release: %w", err)
	}
	installDir, err := flyctlInstallDir()
	if err != nil {
		return err
	}

	return installUnixReleaseFiles(filepath.Join(installDir, "bin", "flyctl"), binary)
}

func installUnixReleaseFiles(target string, binary []byte) error {
	dir := filepath.Dir(target)
	alias := filepath.Join(dir, "fly")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmpBinary, err := writeUpgradeTemp(dir, filepath.Base(target), bytes.NewReader(binary))
	if err != nil {
		return err
	}
	if err := replaceWithSymlink(alias, filepath.Base(target)); err != nil {
		_ = os.Remove(tmpBinary)

		return err
	}
	if err := os.Rename(tmpBinary, target); err != nil {
		_ = os.Remove(tmpBinary)

		return err
	}

	return nil
}

func replaceWithSymlink(target, destination string) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".fly-upgrade-link-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)

		return err
	}
	if err := os.Remove(tmpPath); err != nil {
		return err
	}
	if err := os.Symlink(destination, tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)

		return err
	}

	return nil
}
