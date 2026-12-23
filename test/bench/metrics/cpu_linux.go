//go:build linux

package metrics

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"sync"
)

const CPUSource = "/proc/<pid>/stat (utime + stime, AT_CLKTCK)"

// Read the kernel's auxiliary vector so that neither cgo nor getconf is needed.
var clockTicks = sync.OnceValues(func() (uint64, error) {
	data, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return 0, err
	}
	const word = strconv.IntSize / 8
	read := func(b []byte) uint64 {
		if word == 4 {
			return uint64(binary.NativeEndian.Uint32(b))
		}
		return binary.NativeEndian.Uint64(b)
	}
	for len(data) >= 2*word {
		if read(data) == 17 { // AT_CLKTCK
			return read(data[word:]), nil
		}
		data = data[2*word:]
	}
	return 0, fmt.Errorf("AT_CLKTCK missing in /proc/self/auxv")
})

func CPUSeconds(_ context.Context, pid int) (float64, error) {
	ticks, err := clockTicks()
	if err != nil {
		return 0, err
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	return procSeconds(string(stat), ticks)
}
