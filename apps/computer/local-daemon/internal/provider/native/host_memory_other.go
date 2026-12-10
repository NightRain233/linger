//go:build !darwin && !linux && !windows

package native

func hostTotalMemoryBytes() uint64 {
	return 0
}
