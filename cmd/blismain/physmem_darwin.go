package blismain

import (
	"encoding/binary"
	"syscall"
)

// physicalMemory is the machine's memory in bytes (sysctl hw.memsize), 0 when unknown.
func physicalMemory() uint64 {
	s, err := syscall.Sysctl("hw.memsize")
	if err != nil || len(s) == 0 || len(s) > 8 {
		return 0
	}
	// Sysctl drops a trailing zero byte: the little-endian value's high bytes come back short.
	var b [8]byte
	copy(b[:], s)
	return binary.LittleEndian.Uint64(b[:])
}
