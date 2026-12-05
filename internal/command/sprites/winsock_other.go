//go:build !windows

package sprites

// isWinsockRetryable reports whether err is a Winsock error that may pass,
// which it never is off Windows.
func isWinsockRetryable(error) bool { return false }
