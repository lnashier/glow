package diskqueue

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"syscall"
)

// fakeFS is a file system in memory that can fail, and that shows what is left after a crash.
type fakeFS struct {
	mu     sync.Mutex
	now    map[string]*inode // what processes see
	synced map[string]*inode // names that survive a loss of power
	space  int               // bytes that can still be written, no limit if negative

	failSync bool
	failRead bool

	ops     int
	atOp    int    // when to call onCrash
	onCrash func() // called with the lock held, before the operation
}

type inode struct {
	now     []byte
	synced  []byte
	handles int
}

func newFakeFS() *fakeFS {
	return &fakeFS{now: make(map[string]*inode), synced: make(map[string]*inode), space: -1}
}

func (f *fakeFS) begin() func() {
	f.mu.Lock()
	f.ops++
	if f.ops == f.atOp {
		f.onCrash()
	}
	return f.mu.Unlock
}

// afterKill returns what is there after the process has ended. The caller must hold the lock.
func (f *fakeFS) afterKill() *fakeFS {
	c := newFakeFS()
	for name, n := range f.now {
		c.now[name] = &inode{now: bytes.Clone(n.now), synced: bytes.Clone(n.synced)}
	}
	for name, n := range f.synced {
		if f.now[name] == n {
			c.synced[name] = c.now[name]
			continue
		}
		c.synced[name] = &inode{now: bytes.Clone(n.now), synced: bytes.Clone(n.synced)}
	}
	return c
}

// afterPowerLoss is like afterKill, but only synced data is certain to be there. For anything else, some pages are written and
// others are not.
func (f *fakeFS) afterPowerLoss(rnd *rand.Rand) *fakeFS {
	const page = 64 // smaller than in reality, so that there are more cases
	c := newFakeFS()
	names := maps.Clone(f.now)
	maps.Copy(names, f.synced)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		n := f.synced[name]
		if rnd.IntN(2) == 0 {
			n = f.now[name]
		}
		if n == nil {
			continue
		}
		data := bytes.Clone(n.synced)
		if len(n.now) > len(data) {
			data = append(data, make([]byte, rnd.IntN(len(n.now)-len(data)+1))...)
		} else if rnd.IntN(2) == 0 {
			data = data[:len(n.now)]
		}
		for at := 0; at < len(data); at += page {
			end := min(at+page, len(data), len(n.now))
			if at < end && rnd.IntN(2) == 0 {
				copy(data[at:end], n.now[at:end])
			}
		}
		c.now[name] = &inode{now: data, synced: bytes.Clone(data)}
		c.synced[name] = c.now[name]
	}
	return c
}

func (f *fakeFS) list() ([]string, error) {
	defer f.begin()()
	return slices.Sorted(maps.Keys(f.now)), nil
}

func (f *fakeFS) read(name string) ([]byte, error) {
	defer f.begin()()
	n, ok := f.now[name]
	if !ok {
		return nil, errNotFound
	}
	return bytes.Clone(n.now), nil
}

func (f *fakeFS) open(name string, create bool) (file, error) {
	defer f.begin()()
	n, ok := f.now[name]
	switch {
	case ok && create:
		n.now = nil
	case !ok && create:
		if f.space == 0 {
			return nil, syscall.ENOSPC
		}
		n = &inode{}
		f.now[name] = n
	case !ok:
		return nil, errNotFound
	}
	n.handles++
	return &fakeFile{fs: f, n: n}, nil
}

func (f *fakeFS) rename(from, to string) error {
	defer f.begin()()
	n, ok := f.now[from]
	if !ok {
		return errNotFound
	}
	if old := f.now[to]; old != nil && old.handles > 0 {
		// Windows can't do this, so the queue must not rely on it
		return errReplaceOpen
	}
	delete(f.now, from)
	f.now[to] = n
	return nil
}

func (f *fakeFS) remove(name string) error {
	defer f.begin()()
	if _, ok := f.now[name]; !ok {
		return errNotFound
	}
	if f.space >= 0 {
		f.space += len(f.now[name].now)
	}
	delete(f.now, name)
	return nil
}

func (f *fakeFS) syncDir() error {
	defer f.begin()()
	if f.failSync {
		return syscall.EIO
	}
	f.synced = maps.Clone(f.now)
	return nil
}

var errReplaceOpen = errors.New("target of rename is open")

type fakeFile struct {
	fs     *fakeFS
	n      *inode
	closed bool
}

func (f *fakeFile) ReadAt(p []byte, off int64) (int, error) {
	defer f.fs.begin()()
	if f.fs.failRead {
		return 0, syscall.EIO
	}
	if off >= int64(len(f.n.now)) {
		return 0, io.EOF
	}
	n := copy(p, f.n.now[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *fakeFile) WriteAt(p []byte, off int64) (int, error) {
	defer f.fs.begin()()
	n := len(p)
	if grow := int(off) + len(p) - len(f.n.now); grow > 0 {
		if f.fs.space >= 0 {
			if grow > f.fs.space {
				// A part of it is written
				n -= grow - f.fs.space
				grow = f.fs.space
			}
			f.fs.space -= grow
		}
		f.n.now = append(f.n.now, make([]byte, grow)...)
	}
	copy(f.n.now[off:], p[:max(n, 0)])
	if n < len(p) {
		return max(n, 0), syscall.ENOSPC
	}
	return n, nil
}

func (f *fakeFile) Truncate(size int64) error {
	defer f.fs.begin()()
	if int(size) < len(f.n.now) {
		if f.fs.space >= 0 {
			f.fs.space += len(f.n.now) - int(size)
		}
		f.n.now = f.n.now[:size]
	}
	return nil
}

func (f *fakeFile) Sync() error {
	defer f.fs.begin()()
	if f.fs.failSync {
		return syscall.EIO
	}
	f.n.synced = bytes.Clone(f.n.now)
	return nil
}

func (f *fakeFile) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if !f.closed {
		f.closed = true
		f.n.handles--
	}
	return nil
}
