package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func installReleaseArchive(archive []byte, assetName string) error {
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

	return installWindowsReleaseFiles(filepath.Join(installDir, "bin"), files["flyctl.exe"], files["wintun.dll"])
}

func installWindowsReleaseFiles(dir string, binary, wintun []byte) (err error) {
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
	temps := make([]string, len(files))
	for i, file := range files {
		temps[i], err = writeUpgradeTemp(dir, filepath.Base(file.path), file.data)
		if err != nil {
			for _, temp := range temps {
				_ = os.Remove(temp)
			}

			return err
		}
	}

	moved := make([]bool, len(files))
	installed := make([]bool, len(files))
	defer func() {
		if err == nil {
			return
		}
		for i := len(files) - 1; i >= 0; i-- {
			_ = os.Remove(temps[i])
			if installed[i] {
				_ = os.Remove(files[i].path)
			}
			if moved[i] {
				_ = os.Rename(files[i].path+".old", files[i].path)
			}
		}
	}()

	for i, file := range files {
		_ = os.Remove(file.path + ".old")
		if renameErr := os.Rename(file.path, file.path+".old"); renameErr == nil {
			moved[i] = true
		} else if !errors.Is(renameErr, os.ErrNotExist) {
			return renameErr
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

func writeUpgradeTemp(dir, name string, data []byte) (path string, err error) {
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
	if err = f.Close(); err != nil {
		return "", err
	}

	return path, nil
}
