package deploy

import (
	"time"

	"golang.org/x/sys/windows"
)

func leaseUptime() time.Duration {
	return windows.DurationSinceBoot()
}
