//go:build darwin

package native

import "golang.org/x/sys/unix"

func hostTotalMemoryBytes() uint64 {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return total
}
