//go:build !unix && !linux

package metrics

import (
	"context"
	"errors"
	"fmt"
	"runtime"
)

const CPUSource = "unsupported"

func CPUSeconds(context.Context, int) (float64, error) {
	return 0, fmt.Errorf("process CPU sampling on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
