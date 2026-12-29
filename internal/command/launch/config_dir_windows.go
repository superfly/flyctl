package launch

import (
	"os"

	"golang.org/x/sys/windows"
)

// Ask Windows which directory it opened. It cleans .. before following
// links, and junctions aren't symlinks to filepath.EvalSymlinks.
func resolveConfigDir(dir string) (string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer f.Close()

	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", &os.PathError{Op: "resolve", Path: dir, Err: err}
		}
		if n < uint32(len(buf)) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		// A short buffer returns the required length including the NUL.
		buf = make([]uint16, n)
	}
}
