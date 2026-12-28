package diskqueue

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// fsys is what the queue needs from the file system. Tests replace it to simulate failures.
type fsys interface {
	list() ([]string, error)
	read(name string) ([]byte, error)
	open(name string, create bool) (file, error)
	rename(from, to string) error // to must not be open, and open files can be renamed and removed
	remove(name string) error
	syncDir() error // makes new names safe
}

type file interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Close() error
}

var errNotFound = fs.ErrNotExist

// osFS is a directory.
type osFS string

func (dir osFS) path(name string) string {
	return filepath.Join(string(dir), name)
}

func (dir osFS) list() ([]string, error) {
	all, err := os.ReadDir(string(dir))
	names := make([]string, len(all))
	for i, e := range all {
		names[i] = e.Name()
	}
	return names, err
}

func (dir osFS) read(name string) ([]byte, error) {
	return os.ReadFile(dir.path(name))
}
