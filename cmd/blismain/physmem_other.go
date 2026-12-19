//go:build !darwin && !linux

package blismain

// physicalMemory is 0 (unknown) where the size is not read: no memory limit is set.
func physicalMemory() uint64 { return 0 }
