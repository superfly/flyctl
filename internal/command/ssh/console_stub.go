//go:build !windows

package ssh

func setupConsole(bool) (func(), error) {
	return func() {}, nil
}
