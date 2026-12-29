//go:build !windows

package launch

import "path/filepath"

func resolveConfigDir(dir string) (string, error) {
	return filepath.EvalSymlinks(dir)
}
