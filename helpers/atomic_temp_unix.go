//go:build !windows

package helpers

import "os"

func createAtomicTemp(dir, base string) (*os.File, error) {
	return os.CreateTemp(dir, base+".*.tmp")
}
