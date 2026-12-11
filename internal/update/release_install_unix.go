//go:build !windows

package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func installReleaseArchive(archive []byte, assetName string) error {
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
	tmpBinary, err := writeUnixUpgradeTemp(dir, filepath.Base(target), binary)
	if err != nil {
		return err
	}
	tmpAlias, err := os.CreateTemp(dir, ".fly-upgrade-link-*")
	if err != nil {
		_ = os.Remove(tmpBinary)

		return err
	}
	tmpAliasPath := tmpAlias.Name()
	if err := tmpAlias.Close(); err != nil {
		_ = os.Remove(tmpBinary)
		_ = os.Remove(tmpAliasPath)

		return err
	}
	if err := os.Remove(tmpAliasPath); err != nil {
		_ = os.Remove(tmpBinary)

		return err
	}
	if err := os.Symlink(filepath.Base(target), tmpAliasPath); err != nil {
		_ = os.Remove(tmpBinary)

		return err
	}

	files := []struct {
		path string
		temp string
	}{
		{target, tmpBinary},
		{alias, tmpAliasPath},
	}
	for _, file := range files {
		if err := os.Remove(file.path + ".old"); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(tmpBinary)
			_ = os.Remove(tmpAliasPath)

			return err
		}
	}
	moved := make([]bool, len(files))
	installed := make([]bool, len(files))
	var installErr error
	defer func() {
		if installErr == nil {
			return
		}
		for i := len(files) - 1; i >= 0; i-- {
			_ = os.Remove(files[i].temp)
			if installed[i] {
				_ = os.Remove(files[i].path)
			}
			if moved[i] {
				_ = os.Rename(files[i].path+".old", files[i].path)
			}
		}
	}()
	for i, file := range files {
		if installErr = os.Rename(file.path, file.path+".old"); installErr == nil {
			moved[i] = true
		} else if !errors.Is(installErr, os.ErrNotExist) {
			return installErr
		} else {
			installErr = nil
		}
	}
	for i, file := range files {
		if installErr = os.Rename(file.temp, file.path); installErr != nil {
			return installErr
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

func writeUnixUpgradeTemp(dir, name string, data []byte) (path string, err error) {
	f, err := os.CreateTemp(dir, "."+name+"-upgrade-*")
	if err != nil {
		return "", err
	}
	path = f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Chmod(0o755); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}

	return path, nil
}
