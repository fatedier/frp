//go:build unix && !linux

package metrics

import (
	"context"
	"os/exec"
	"strconv"
)

const CPUSource = "ps -o cputime= -p <pid>"

func CPUSeconds(ctx context.Context, pid int) (float64, error) {
	out, err := exec.CommandContext(ctx, "ps", "-o", "cputime=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, err
	}
	return psSeconds(string(out))
}
