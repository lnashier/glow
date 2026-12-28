package diskqueue

import (
	"errors"
	"os"
	"syscall"
	"time"
	"unsafe"
)

const (
	errorSharingViolation = syscall.Errno(32)
	errorHandleDiskFull   = syscall.Errno(39)
	errorDiskFull         = syscall.Errno(112)
	errorDiskQuota        = syscall.Errno(1295)

	moveReplaceExisting = 0x1
	moveWriteThrough    = 0x8
)

var moveFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("MoveFileExW")

// open allows others to rename and delete the file while it is open, as on other systems. os.OpenFile doesn't.
func (dir osFS) open(name string, create bool) (file, error) {
	path := dir.path(name)
	mode := uint32(syscall.OPEN_EXISTING)
	if create {
		mode = syscall.CREATE_ALWAYS
	}
	var f *os.File
	err := patiently(func() error {
		h, err := createFile(path, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, mode)
		if err == nil {
			f = os.NewFile(uintptr(h), path)
		}
		return err
	})
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return f, nil
}

func createFile(path string, share, mode uint32) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, share, nil, mode, syscall.FILE_ATTRIBUTE_NORMAL, 0)
}

// rename returns after the new name is on the disk. The target must not be open.
func (dir osFS) rename(from, to string) error {
	from, to = dir.path(from), dir.path(to)
	a, err := syscall.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := syscall.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	err = patiently(func() error {
		ok, _, err := moveFileEx.Call(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)), moveReplaceExisting|moveWriteThrough)
		if ok == 0 {
			return err
		}
		return nil
	})
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

func (dir osFS) remove(name string) error {
	return patiently(func() error { return os.Remove(dir.path(name)) })
}

// syncDir does nothing. A directory can't be synced here, so rename does the work.
func (dir osFS) syncDir() error {
	return nil
}

// patiently tries again for a moment, because programs such as virus scanners open new files for a short time.
func patiently(f func() error) error {
	err := f()
	for wait := time.Millisecond; wait < 200*time.Millisecond; wait *= 2 {
		if !errors.Is(err, errorSharingViolation) && !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			break
		}
		time.Sleep(wait)
		err = f()
	}
	return err
}

// diskFull reports whether there was no space. Windows never returns ENOSPC, but the simulated disk of the tests does.
func diskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, errorDiskFull) || errors.Is(err, errorHandleDiskFull) || errors.Is(err, errorDiskQuota)
}
