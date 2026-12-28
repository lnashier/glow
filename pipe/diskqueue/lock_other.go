//go:build !darwin && !linux && !windows

package diskqueue

import (
	"errors"
	"fmt"
	"runtime"
)

// Locks and deleting open files work differently on other systems, and nobody has tested the queue there.
func lock(string) (func() error, error) {
	return nil, fmt.Errorf("diskqueue on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
