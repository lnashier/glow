package diskqueue

import (
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
)

// lock makes sure that the queue is open only once. Nobody else can open the file while this process has it, and the system
// closes it when the process ends, also after a crash.
func lock(dir string) (unlock func() error, err error) {
	h, err := createFile(filepath.Join(dir, "lock"), 0, syscall.OPEN_ALWAYS)
	if errors.Is(err, errorSharingViolation) {
		return nil, fmt.Errorf("%w: %s", ErrInUse, dir)
	}
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return func() error { return syscall.CloseHandle(h) }, nil
}
