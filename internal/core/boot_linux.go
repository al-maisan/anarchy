// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"syscall"
	"time"
	"unsafe"
)

const clockBoottime = 7 // CLOCK_BOOTTIME, linux/time.h

// bootTime reads CLOCK_BOOTTIME: the time since boot, suspend included.
func bootTime() (time.Duration, error) {
	var ts syscall.Timespec
	if _, _, e := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockBoottime, uintptr(unsafe.Pointer(&ts)), 0); uintptr(e) != 0 {
		return 0, e
	}
	return time.Duration(ts.Nano()), nil
}
