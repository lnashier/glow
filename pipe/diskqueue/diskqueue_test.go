package diskqueue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/queuetest"
)

var ctx = context.Background()

func mustOpen(t *testing.T, dir string, opt ...Option) *Queue {
	t.Helper()
	q, err := Open(dir, opt...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q
}

func publish(t *testing.T, q *Queue, messages ...pipe.Message) {
	t.Helper()
	if err := q.Publish(ctx, messages...); err != nil {
		t.Fatal(err)
	}
}

func message(i, size int) pipe.Message {
	return pipe.Message{ID: fmt.Sprintf("m%d", i), Body: bytes.Repeat([]byte("x"), size)}
}

// receive accepts n messages.
func receive(t *testing.T, q *Queue, n int) []delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var got []delivery
	err := q.Receive(ctx, func(d delivery) bool {
		got = append(got, d)
		if len(got) == n {
			cancel()
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("got %d messages, want %d", len(got), n)
	}
	return got
}

func segmentSize(n int64) Option {
	return func(q *Queue) { q.segmentSize = n }
}

func TestQueue(t *testing.T) {
	for name, opt := range map[string][]Option{
		"default":        nil,
		"small segments": {segmentSize(500)},
	} {
		t.Run(name, func(t *testing.T) {
			queuetest.Run(t, func(t *testing.T) pipe.Queue { return mustOpen(t, t.TempDir(), opt...) })
		})
	}
}

func TestReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not", "there")
	q := mustOpen(t, dir)
	want := pipe.Message{ID: "1", Key: "key", Headers: map[string]string{"a": "b"}, Body: []byte("body")}
	publish(t, q, want, message(2, 10), message(3, 10))
	got := receive(t, q, 3)
	_ = got[1].Ack(ctx)
	_ = got[2].Release(ctx, pipe.Redelivery{After: time.Hour})
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	q = mustOpen(t, dir)
	if q.Len() != 2 {
		t.Fatalf("got %d messages, want 2", q.Len())
	}
	// The first one was in progress, and waiting for the time to release the other one is over
	got = receive(t, q, 2)
	m := got[0].Item
	if m.ID != "1" || m.Key != want.Key || !maps.Equal(m.Headers, want.Headers) || string(m.Body) != "body" || got[1].ID != "m3" {
		t.Errorf("got %+v and %s", m, got[1].ID)
	}
	if got[0].Attempt != 2 || got[1].Attempt != 2 {
		t.Errorf("got attempts %d and %d, want 2", got[0].Attempt, got[1].Attempt)
	}
}

func TestClosed(t *testing.T) {
	q := mustOpen(t, t.TempDir())
	publish(t, q, message(1, 1))
	d := receive(t, q, 1)[0]
	done := make(chan error)
	go func() { done <- q.Receive(ctx, func(delivery) bool { return true }) }()
	time.Sleep(10 * time.Millisecond)
	if err := errors.Join(q.Close(), q.Close()); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"receive": <-done,
		"publish": q.Publish(ctx, message(2, 1)),
		"ack":     d.Ack(ctx),
		"release": d.Release(ctx, pipe.Redelivery{}),
	} {
		if !errors.Is(err, ErrClosed) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestInUse(t *testing.T) {
	dir := t.TempDir()
	q := mustOpen(t, dir)
	if _, err := Open(dir); !errors.Is(err, ErrInUse) {
		t.Errorf("got %v", err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	mustOpen(t, dir)
}

// Calls that arrive together share a sync.
func TestSharedSync(t *testing.T) {
	fs := &countingFS{fakeFS: newFakeFS()}
	q, err := open(fs)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() { publish(t, q, message(i, 1)) })
	}
	wg.Wait()
	if n := fs.syncs.Load(); n > 100 {
		t.Errorf("%d syncs for 200 calls", n)
	}
}

type countingFS struct {
	*fakeFS
	syncs atomic.Int64
}

func (fs *countingFS) open(name string, create bool) (file, error) {
	f, err := fs.fakeFS.open(name, create)
	return &countingFile{f, fs}, err
}

type countingFile struct {
	file
	fs *countingFS
}

func (f *countingFile) Sync() error {
	f.fs.syncs.Add(1)
	time.Sleep(time.Millisecond)
	return f.file.Sync()
}

func TestBadMaxBytes(t *testing.T) {
	dir := t.TempDir()
	if q, err := Open(dir, MaxBytes(-1)); err == nil || !strings.Contains(err.Error(), "MaxBytes") {
		t.Errorf("got %v, %v", q, err)
	}
	// The directory can still be used, without a limit
	if err := mustOpen(t, dir, MaxBytes(0)).Publish(t.Context(), pipe.Message{Body: []byte("a")}); err != nil {
		t.Error(err)
	}
}

func TestMaxBytes(t *testing.T) {
	const limit = 100_000
	dir := t.TempDir()
	q := mustOpen(t, dir, MaxBytes(limit))
	if err := q.Publish(ctx, message(0, limit)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
	n := 0
	for ; ; n++ {
		err := q.Publish(ctx, message(n, 1000))
		if errors.Is(err, pipe.ErrQueueFull) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if n < 85 {
		t.Errorf("full after %d messages", n)
	}
	if got := sizeOf(t, dir); got > limit {
		t.Errorf("files have %d bytes, the limit is %d", got, limit)
	}
	// There is room again once more than half of them are done
	for _, d := range receive(t, q, n)[:n*2/3] {
		_ = d.Ack(ctx)
	}
	for i := range n / 2 {
		publish(t, q, message(n+i, 1000))
	}
	if q.Len() != n-n*2/3+n/2 {
		t.Errorf("%d messages are left", q.Len())
	}
}

func sizeOf(t *testing.T, dir string) (n int64) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if info, err := f.Info(); err == nil {
			n += info.Size()
		}
	}
	return n
}

// Messages that are never done don't keep the files of all the others.
func TestStuckMessages(t *testing.T) {
	dir := t.TempDir()
	q := mustOpen(t, dir, segmentSize(20_000))
	stuck := make(map[string]delivery)
	for i := range 200 {
		var group []pipe.Message
		for j := range 10 {
			group = append(group, message(10*i+j, 1000))
		}
		publish(t, q, group...)
		for _, d := range receive(t, q, 10) {
			if d.ID == fmt.Sprintf("m%d", 200*(i/20)) {
				stuck[d.ID] = d
				continue
			}
			_ = d.Ack(ctx)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for sizeOf(t, dir) > 100_000 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := sizeOf(t, dir); got > 100_000 {
		t.Errorf("files have %d bytes for 10 messages of 1000 bytes", got)
	}
	// They were moved meanwhile, and can still be used
	_ = stuck["m0"].Ack(ctx)
	_ = stuck["m200"].Release(ctx, pipe.Redelivery{})
	if d := receive(t, q, 1)[0]; d.ID != "m200" || d.Attempt != 2 || len(d.Item.Body) != 1000 {
		t.Errorf("got %s with attempt %d", d.ID, d.Attempt)
	}
	_ = q.Close()
	q = mustOpen(t, dir)
	got := drain(t, q)
	if len(got) != 9 || got["m0"] != 0 {
		t.Errorf("got %v", got)
	}
}

// A message that is delivered again and again doesn't make the state grow forever.
func TestStateStaysSmall(t *testing.T) {
	dir := t.TempDir()
	q := mustOpen(t, dir)
	publish(t, q, message(1, 1), message(2, 1))
	_ = receive(t, q, 1)[0].Ack(ctx)
	n := 0
	stop, cancel := context.WithCancel(ctx)
	if err := q.Receive(stop, func(d delivery) bool {
		if n++; n == 20_000 {
			cancel()
		}
		_ = d.Release(ctx, pipe.Redelivery{})
		return true
	}); err != nil {
		t.Fatal(err)
	}
	_ = q.Close()
	if got := sizeOf(t, dir); got > 200_000 {
		t.Errorf("files have %d bytes", got)
	}
	q = mustOpen(t, dir)
	if d := receive(t, q, 1)[0]; d.ID != "m2" || d.Attempt != 20_001 || q.Len() != 1 {
		t.Errorf("got %s with attempt %d, %d messages", d.ID, d.Attempt, q.Len())
	}
}

// If the short state can't replace the long one, nothing is forgotten.
func TestStateRewriteFails(t *testing.T) {
	fs := newFakeFS()
	q, err := open(fs)
	if err != nil {
		t.Fatal(err)
	}
	publish(t, q, message(1, 1), message(2, 1), message(3, 1))
	got := receive(t, q, 3)
	_ = got[0].Ack(ctx)
	fs.mu.Lock()
	other := fs.now[stateName(1)]
	other.handles++ // a program has opened it
	fs.mu.Unlock()
	q.mu.Lock()
	if err := q.active.rewriteState(); !errors.Is(err, errReplaceOpen) {
		t.Errorf("got %v", err)
	}
	q.mu.Unlock()
	_ = got[1].Ack(ctx)
	_ = q.Close()
	if q, err = open(fs); err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if d := receive(t, q, 1)[0]; q.Len() != 1 || d.ID != "m3" || d.Attempt != 2 {
		t.Errorf("got %s with attempt %d, %d messages", d.ID, d.Attempt, q.Len())
	}
}

func TestDiskFull(t *testing.T) {
	fs := newFakeFS()
	q, err := open(fs, segmentSize(2000))
	if err != nil {
		t.Fatal(err)
	}
	publish(t, q, message(0, 100))
	fs.mu.Lock()
	fs.space = 3000
	fs.mu.Unlock()
	n := 1
	for ; ; n++ {
		if err := q.Publish(ctx, message(n, 100)); err != nil {
			if !errors.Is(err, pipe.ErrQueueFull) {
				t.Fatal(err)
			}
			break
		}
	}
	// It goes on once there is space, even though nothing could be written down meanwhile
	fs.mu.Lock()
	fs.space = 0
	fs.mu.Unlock()
	for _, d := range receive(t, q, n) {
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	publish(t, q, message(n+1, 100))
	_ = q.Close()
	if q, err = open(fs); err != nil {
		t.Fatal(err)
	}
	if got := drain(t, q); len(got) != 1 || got[fmt.Sprintf("m%d", n+1)] != 1 {
		t.Errorf("got %v", got)
	}
}

func TestSyncFails(t *testing.T) {
	fs := newFakeFS()
	q, err := open(fs)
	if err != nil {
		t.Fatal(err)
	}
	publish(t, q, message(1, 100))
	set := func(fail bool) {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		fs.failSync = fail
	}
	set(true)
	if err := q.Publish(ctx, message(2, 100)); !errors.Is(err, ErrFailed) || errors.Is(err, pipe.ErrQueueFull) {
		t.Errorf("got %v", err)
	}
	// The next sync would succeed, but that says nothing about the data before
	set(false)
	if err := q.Publish(ctx, message(3, 100)); !errors.Is(err, ErrFailed) {
		t.Errorf("got %v", err)
	}
	if err := q.Receive(ctx, func(delivery) bool { return true }); !errors.Is(err, ErrFailed) {
		t.Errorf("got %v", err)
	}
	_ = q.Close()
	if q, err = open(fs); err != nil {
		t.Fatal(err)
	}
	if got := drain(t, q); got["m1"] != 1 || got["m3"] != 0 {
		t.Errorf("got %v", got)
	}
}

// Every byte of a log is damaged in turn. Damage must never go unnoticed, and must not take other messages with it. The last
// group is the exception, as it could be one that was never confirmed.
func TestDamage(t *testing.T) {
	build := func() *fakeFS {
		fs := newFakeFS()
		q, err := open(fs, segmentSize(400))
		if err != nil {
			t.Fatal(err)
		}
		for i := range 6 {
			publish(t, q, message(3*i, 20), message(3*i+1, 20), message(3*i+2, 20))
		}
		if err := q.Close(); err != nil {
			t.Fatal(err)
		}
		return fs
	}
	fs := build()
	names := slices.DeleteFunc(slices.Sorted(maps.Keys(fs.now)), func(n string) bool { return !strings.HasSuffix(n, logSuffix) })
	if len(names) != 3 {
		t.Fatalf("got files %v, want 3", names)
	}
	for i, name := range names {
		last := i == len(names)-1
		size := len(fs.now[name].now)
		for at := range size {
			fs := build()
			// The salt is different each time, but nothing else
			names := slices.DeleteFunc(slices.Sorted(maps.Keys(fs.now)), func(n string) bool { return !strings.HasSuffix(n, logSuffix) })
			fs.now[names[i]].now[at] ^= 0x10
			q, err := open(fs)
			unused := at >= 36 && at < headerSize
			inLastGroup := last && at >= size-(size-headerSize)/2
			var damage *DamagedError
			switch {
			case unused || inLastGroup:
				if err != nil {
					t.Fatalf("%s, byte %d: %v", name, at, err)
				}
				got := drain(t, q)
				if unused && len(got) != 18 || len(got) < 15 {
					t.Fatalf("%s, byte %d: got only %v", name, at, got)
				}
				_ = q.Close()
				continue
			case !errors.Is(err, ErrDamaged) || !errors.As(err, &damage) || damage.File != name:
				t.Fatalf("%s, byte %d: got %v", name, at, err)
			}

			reported := 0
			q, err = open(fs, SkipDamaged(func(*DamagedError) { reported++ }))
			if err != nil {
				t.Fatalf("%s, byte %d: %v", name, at, err)
			}
			publish(t, q, message(100, 20))
			_ = q.Close()
			// It is repaired now
			if q, err = open(fs); err != nil {
				t.Fatalf("%s, byte %d: open again: %v", name, at, err)
			}
			want := 18 // one is lost, and there is a new one
			if at < headerSize {
				want = 13 // the file can't be read at all
			}
			if got := drain(t, q); len(got) != want || got["m100"] != 1 || reported != 1 {
				t.Fatalf("%s, byte %d: got %d messages, want %d, %d reports", name, at, len(got), want, reported)
			}
			_ = q.Close()
			if _, ok := fs.now[name+damagedSuffix]; !ok {
				t.Fatalf("%s, byte %d: damaged file is gone", name, at)
			}
		}
		if last {
			break
		}
		// The end of a file is missing
		fs := build()
		fs.now[name].now = fs.now[name].now[:size-66]
		if _, err := open(fs); !errors.Is(err, ErrDamaged) {
			t.Fatalf("%s is too short: got %v", name, err)
		}
	}
}

// Data goes bad after the queue was opened.
func TestDamageWhileOpen(t *testing.T) {
	fs := newFakeFS()
	q, err := open(fs)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	publish(t, q, message(1, 100))
	fs.mu.Lock()
	for _, n := range fs.now {
		n.now[len(n.now)-1] ^= 1
	}
	fs.mu.Unlock()
	if err := q.Receive(ctx, func(delivery) bool { t.Error("damaged message was delivered"); return true }); !errors.Is(err, ErrDamaged) {
		t.Errorf("got %v", err)
	}
}

// A message that contains a log is not mistaken for one, even if the record around it is damaged.
func TestLogInMessage(t *testing.T) {
	fs := newFakeFS()
	q, _ := open(fs)
	publish(t, q, message(1, 10), message(2, 10))
	_ = q.Close()
	log := fs.now[logName(1)].now

	fs = newFakeFS()
	q, _ = open(fs)
	publish(t, q, pipe.Message{ID: "log", Body: log})
	publish(t, q, message(3, 10))
	_ = q.Close()
	fs.now[logName(1)].now[headerSize+recordHeader] ^= 1
	q, err := open(fs, SkipDamaged(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if got := drain(t, q); len(got) != 1 || got["m3"] != 1 {
		t.Errorf("got %v, want only m3", got)
	}
}

func BenchmarkPublish(b *testing.B) {
	for _, n := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("group=%d", n), func(b *testing.B) {
			q, err := Open(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer q.Close()
			group := make([]pipe.Message, n)
			for i := range group {
				group[i] = message(i, 1000)
			}
			for b.Loop() {
				if err := q.Publish(ctx, group...); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.N*n)/b.Elapsed().Seconds(), "messages/s")
		})
	}
}

func BenchmarkReceive(b *testing.B) {
	q, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer q.Close()
	group := make([]pipe.Message, 1000)
	for i := range group {
		group[i] = message(i, 1000)
	}
	for q.Len() < b.N {
		if err := q.Publish(ctx, group...); err != nil {
			b.Fatal(err)
		}
	}
	stop, cancel := context.WithCancel(ctx)
	n := 0
	b.ResetTimer()
	_ = q.Receive(stop, func(d delivery) bool {
		_ = d.Ack(ctx)
		if n++; n == b.N {
			cancel()
		}
		return true
	})
}
