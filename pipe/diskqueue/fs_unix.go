//go:build !windows

package diskqueue

import (
	"errors"
	"os"
	"syscall"
)

func (dir osFS) open(name string, create bool) (file, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(dir.path(name), flags, 0o600)
	if err != nil {
		return nil, err // not f, which would not be nil anymore
	}
	return f, nil
}

func (dir osFS) rename(from, to string) error {
	return os.Rename(dir.path(from), dir.path(to))
}

func (dir osFS) remove(name string) error {
	return os.Remove(dir.path(name))
}

func (dir osFS) syncDir() error {
	d, err := os.Open(string(dir))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// diskFull reports whether there was no space.
func diskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
