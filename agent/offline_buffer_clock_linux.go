//go:build linux

package agent

import (
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// bootClock returns the time since boot, counting suspend. Unlike the wall
// clock it doesn't jump when the time is set, so it measures how long ago a
// sample was taken even if the system clock is wrong or corrected meanwhile.
func bootClock() (time.Duration, bool) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0, false
	}
	return time.Duration(ts.Nano()), true
}

// currentBootID identifies the boot, so boot clock readings from before a reboot aren't compared.
func currentBootID() string {
	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(id))
}
