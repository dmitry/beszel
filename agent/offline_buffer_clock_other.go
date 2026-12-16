//go:build !linux

package agent

import "time"

// bootClock isn't used outside Linux: sample ages come from the wall clock,
// which counts sleep, unlike the monotonic clock on these systems.
func bootClock() (time.Duration, bool) {
	return 0, false
}

func currentBootID() string {
	return ""
}
