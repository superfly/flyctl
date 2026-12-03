package ssh

import "fmt"

// consoleModes keeps restoration tied to handles whose modes we actually changed.
func consoleModes(handles []uintptr, modes []uint32, get func(uintptr) (uint32, error), set func(uintptr, uint32) error, redirected func(uintptr, error) bool, reportOptionalError func(error)) (func(), error) {
	var restore []func()
	cleanup := func() {
		for i := len(restore) - 1; i >= 0; i-- {
			restore[i]()
		}
	}
	for i, handle := range handles {
		mode, err := get(handle)
		if err == nil {
			if err = set(handle, mode|modes[i]); err != nil {
				err = fmt.Errorf("set console mode: %w", err)
			}
		} else if redirected(handle, err) {
			continue
		} else {
			err = fmt.Errorf("read console mode: %w", err)
		}
		if err != nil {
			if reportOptionalError != nil {
				reportOptionalError(err)
				continue
			}
			cleanup()

			return nil, err
		}
		restore = append(restore, func() { _ = set(handle, mode) })
	}

	return cleanup, nil
}
