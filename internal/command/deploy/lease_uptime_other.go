//go:build !darwin && !linux && !windows

package deploy

import "time"

func leaseUptime() time.Duration { return 0 }
