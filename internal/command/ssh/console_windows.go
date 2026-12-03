package ssh

import (
	"errors"
	"os"

	"github.com/Azure/go-ansiterm/winterm"
	"github.com/superfly/flyctl/terminal"
	"golang.org/x/sys/windows"
)

func setupConsole(allocPTY bool) (func(), error) {
	handles := []uintptr{os.Stdin.Fd(), os.Stdout.Fd(), os.Stderr.Fd()}
	modes := []uint32{winterm.ENABLE_VIRTUAL_TERMINAL_INPUT, winterm.ENABLE_VIRTUAL_TERMINAL_PROCESSING, winterm.ENABLE_VIRTUAL_TERMINAL_PROCESSING}
	var reportOptionalError func(error)
	if !allocPTY {
		// A remote command only needs local output processing.
		handles, modes = handles[1:], modes[1:]
		reportOptionalError = func(err error) { terminal.Debugf("Unable to configure console output: %v\n", err) }
	}

	return consoleModes(handles, modes, winterm.GetConsoleMode, winterm.SetConsoleMode, redirectedHandle, reportOptionalError)
}

func redirectedHandle(handle uintptr, err error) bool {
	if !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		return false
	}
	kind, typeErr := windows.GetFileType(windows.Handle(handle))
	return typeErr == nil && (kind == windows.FILE_TYPE_DISK || kind == windows.FILE_TYPE_PIPE || kind == windows.FILE_TYPE_CHAR)
}
