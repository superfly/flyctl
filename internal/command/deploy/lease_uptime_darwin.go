package deploy

import (
	"time"

	"golang.org/x/sys/unix"
)

func leaseUptime() time.Duration {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &ts) != nil {
		return 0
	}

	return time.Duration(ts.Nano())
}
