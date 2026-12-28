// Package diskqueue has a [pipe.Queue] that keeps its messages in files on the local disk.
//
//	queue, err := diskqueue.Open("/var/lib/orders", diskqueue.MaxBytes(10<<30))
//	if err != nil {
//		return err
//	}
//	defer queue.Close()
//
// A message is safe once Publish has returned nil. It survives a crash of the process and of the machine, but not the loss of
// the disk. Messages are delivered at least once, and commonly in the order they were published.
//
// Only one process at a time can open a queue, and the directory must be on a local disk. It works on Linux, macOS and Windows.
// [Open] returns an error on other systems.
package diskqueue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

var (
	// ErrClosed is returned when the queue is used after [Queue.Close].
	ErrClosed = errors.New("queue is closed")
	// ErrInUse is returned by [Open] when the queue is open already, in this process or another one.
	ErrInUse = errors.New("queue is in use")
	// ErrDamaged is in every [DamagedError].
	ErrDamaged = errors.New("queue is damaged")
	// ErrFailed is returned after the disk has failed to store data. It is not known what is on the disk then. Close the queue
	// and open it again.
	ErrFailed = errors.New("queue has failed")
	// ErrTooLarge is returned by Publish for a message that could never fit, see [MaxBytes].
	ErrTooLarge = errors.New("message is too large")
)

// DamagedError tells which part of the queue can't be read.
type DamagedError struct {
	File   string
	Offset int64
	Bytes  int64
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("%v: %d bytes at %d in %s", ErrDamaged, e.Bytes, e.Offset, e.File)
}

func (e *DamagedError) Unwrap() error {
	return ErrDamaged
}

// Option configures a queue.
type Option func(*Queue)

// MaxBytes limits the size of the files. When there is no room, Publish returns [pipe.ErrQueueFull] at once. By default, or if n is
// zero, only the disk is the limit. [Open] returns an error if n is negative.
//
// Space of acknowledged messages is not free right away, so the queue can be full when the messages left in it take up only
// half of the limit.
func MaxBytes(n int64) Option {
	return func(q *Queue) {
		q.maxBytes = n
	}
}

// SkipDamaged makes [Open] go on without the messages that can't be read, instead of returning an error. These messages are
// lost. It calls report for each damaged part, unless report is nil, and keeps a copy of the file, with .damaged at the end of
// its name.
func SkipDamaged(report func(*DamagedError)) Option {
	return func(q *Queue) {
		q.skipDamaged = true
		q.report = report
	}
}

const (
	defaultSegmentSize = 64 << 20
	minSegmentSize     = 64 << 10
)

// Queue is a queue on the local disk. Create one with [Open]. It is safe for concurrent use.
type Queue struct {
	fs          fsys
	unlock      func() error
	maxBytes    int64
	segmentSize int64
	skipDamaged bool
	report      func(*DamagedError)

	requests  chan *request
	tidy      chan struct{} // tells the writer that there is something to clean up
	closing   chan struct{}
	closeOnce sync.Once
	closeErr  error
	writer    sync.WaitGroup

	// These belong to the writer
	lastBase  uint64 // of the last segment created
	nextSeq   uint64
	nextGroup uint64

	mu       sync.Mutex // guards the fields below, and what the segments and entries say
	failure  error      // set when the queue can't be used anymore
	segments []*segment // the oldest one first
	active   *segment   // where the writer appends, nil if the next message needs a new one. Only the writer changes it
	ready    []*entry
	wake     chan struct{} // closed when there is something in ready, or the queue can't be used anymore
}

var _ pipe.KeyedQueue = (*Queue)(nil)

// entry is a message that is not acknowledged yet. Its content is only on the disk.
type entry struct {
	segment  *segment
	seq      uint64
	offset   int64
	size     int64
	attempts uint32
	done     bool
}

// Open opens the queue in the directory, and creates it if there is none. Close it when it is not needed anymore, after
// [pipe.Pipeline.Run] has returned.
//
// It reads all the messages to check them, so it takes a while if there are many. It returns a [DamagedError] if messages that
// were safe can't be read, see [SkipDamaged].
func Open(dir string, opt ...Option) (*Queue, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := lock(dir)
	if err != nil {
		return nil, err
	}
	q, err := open(osFS(dir), opt...)
	if err != nil {
		return nil, errors.Join(err, unlock())
	}
	q.unlock = unlock
	return q, nil
}

func open(fs fsys, opt ...Option) (*Queue, error) {
	q := &Queue{
		fs:        fs,
		unlock:    func() error { return nil },
		requests:  make(chan *request),
		tidy:      make(chan struct{}, 1),
		closing:   make(chan struct{}),
		wake:      make(chan struct{}),
		nextSeq:   1,
		nextGroup: 1,
	}
	for _, o := range opt {
		o(q)
	}
	if q.maxBytes < 0 {
		return nil, fmt.Errorf("MaxBytes must not be negative, got %d", q.maxBytes)
	}
	if q.segmentSize == 0 {
		q.segmentSize = defaultSegmentSize
		if q.maxBytes > 0 {
			// Few files, but small enough to free space early
			q.segmentSize = min(max(q.maxBytes/8, minSegmentSize), max(q.maxBytes/100, defaultSegmentSize))
		}
	}
	if err := q.recover(); err != nil {
		for _, s := range q.segments {
			s.close()
		}
		return nil, err
	}
	q.writer.Go(q.write)
	return q, nil
}

// Close closes the queue. Messages in progress are delivered again after the next [Open].
func (q *Queue) Close() error {
	q.closeOnce.Do(func() {
		close(q.closing)
		q.writer.Wait()

		q.mu.Lock()
		defer q.mu.Unlock()
		q.failure = ErrClosed
		q.wakeAll()
		var errs []error
		for _, s := range q.segments {
			// This is not needed to keep messages, but saves delivering them again
			errs = append(errs, s.syncState())
			s.dead = true
			if s.readers == 0 {
				s.close()
			}
		}
		q.closeErr = errors.Join(append(errs, q.unlock())...)
	})
	return q.closeErr
}

// KeepsKeys returns true. Only one process can open the queue, so messages with the same key are always in the same one. See
// [pipe.KeyedQueue].
func (q *Queue) KeepsKeys() bool {
	return true
}

// Len returns the number of messages in the queue, including the ones in progress.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, s := range q.segments {
		n += len(s.live)
	}
	return n
}

// Publish stores the messages. They are safe when it returns nil. See [pipe.Queue].
//
// It waits for the disk, which can take several milliseconds. Calls made at the same time share that wait, so publish from
// several goroutines, or many messages at once.
func (q *Queue) Publish(ctx context.Context, messages ...pipe.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(messages) == 0 {
		return nil
	}
	r := &request{done: make(chan error, 1)}
	for _, m := range messages {
		d := encode(m)
		if size := int64(len(d)); size > maxRecord || q.maxBytes > 0 && size > q.maxBytes-headerSize {
			return pipe.Permanent(fmt.Errorf("%w: %d bytes", ErrTooLarge, size))
		}
		r.records = append(r.records, d)
		r.size += int64(len(d))
	}
	select {
	case q.requests <- r:
	case <-q.closing:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Receive delivers messages until ctx is done. See [pipe.Source]. When it is called more than once at the same time, each
// message goes to one of the callers.
//
// How long to wait before a message is delivered again is forgotten when the queue is closed.
func (q *Queue) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	for {
		e, attempt, m, err := q.next(ctx)
		if e == nil || err != nil {
			return err
		}
		if !emit(pipe.Delivery[pipe.Message]{
			Item:    m,
			ID:      m.ID,
			Attempt: attempt,
			Ack:     func(context.Context) error { return q.ack(e) },
			Release: func(_ context.Context, r pipe.Redelivery) error { return q.release(e, r) },
		}) {
			q.refuse(e)
			return nil
		}
	}
}

// next waits for a message. It returns nil if ctx is done first.
func (q *Queue) next(ctx context.Context) (*entry, int, pipe.Message, error) {
	for {
		if ctx.Err() != nil {
			return nil, 0, pipe.Message{}, nil
		}
		q.mu.Lock()
		if q.failure != nil {
			defer q.mu.Unlock()
			return nil, 0, pipe.Message{}, q.failure
		}
		if len(q.ready) == 0 {
			wake := q.wake
			q.mu.Unlock()
			select {
			case <-wake:
			case <-ctx.Done():
			}
			continue
		}
		e := q.ready[0]
		q.ready[0] = nil
		q.ready = q.ready[1:]
		// Write it down before the message is delivered, because the message could crash the process
		e.attempts++
		q.note(e.segment, stateAttempt, e)
		s, offset, attempt := e.segment, e.offset, int(e.attempts)
		s.readers++
		q.mu.Unlock()

		m, err := s.read(offset, e.size)

		q.mu.Lock()
		s.readers--
		if s.dead && s.readers == 0 {
			s.close()
		}
		if err != nil {
			err = errors.Join(q.failure, err)
		}
		q.mu.Unlock()
		if err != nil {
			q.refuse(e)
			return nil, 0, pipe.Message{}, err
		}
		return e, attempt, m, nil
	}
}

func (q *Queue) ack(e *entry) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if errors.Is(q.failure, ErrClosed) {
		return q.failure
	}
	if e.done {
		return nil
	}
	e.done = true
	q.note(e.segment, stateAck, e)
	q.forget(e)
	return nil
}

func (q *Queue) release(e *entry, r pipe.Redelivery) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if errors.Is(q.failure, ErrClosed) {
		return q.failure
	}
	if r.Uncounted {
		e.attempts--
		q.note(e.segment, stateAttempt, e)
	}
	if r.After <= 0 {
		q.add(e)
		return nil
	}
	time.AfterFunc(r.After, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.failure == nil {
			q.add(e)
		}
	})
	return nil
}

// refuse puts a message back that was not accepted.
func (q *Queue) refuse(e *entry) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failure != nil {
		return
	}
	e.attempts--
	q.note(e.segment, stateAttempt, e)
	q.ready = slices.Insert(q.ready, 0, e)
	q.wakeAll()
}

// add makes messages ready to be delivered. The caller must hold the lock, also for the functions below.
func (q *Queue) add(e ...*entry) {
	q.ready = append(q.ready, e...)
	q.wakeAll()
}

func (q *Queue) wakeAll() {
	close(q.wake)
	q.wake = make(chan struct{})
}

// note writes down what has happened to a message. If the disk is full, that is done later, and until then a message could be
// delivered again after a crash.
func (q *Queue) note(s *segment, kind byte, e *entry) {
	s.note(kind, e.seq, e.attempts)
	if s.stateTooLarge() {
		q.cleanUp()
	}
}

// forget removes a message that is done.
func (q *Queue) forget(e *entry) {
	s := e.segment
	delete(s.live, e.seq)
	s.liveBytes -= e.size
	switch {
	case s == q.active, s.moving:
		// The writer is using it
	case len(s.live) == 0:
		q.drop(s)
	case s.mostlyDone():
		q.cleanUp()
	}
}

// cleanUp tells the writer that there is something to do.
func (q *Queue) cleanUp() {
	select {
	case q.tidy <- struct{}{}:
	default:
	}
}

// drop deletes the files of a segment. The messages in it must be done or copied.
func (q *Queue) drop(s *segment) {
	q.segments = slices.DeleteFunc(q.segments, func(o *segment) bool { return o == s })
	// If this fails or gets lost, the next Open finds the files again. That does no harm.
	if err := q.fs.remove(logName(s.base)); err == nil || errors.Is(err, errNotFound) {
		_ = q.fs.remove(stateName(s.base))
	}
	s.dead = true
	if s.readers == 0 {
		s.close()
	}
}

// size returns the size of all files.
func (q *Queue) size() int64 {
	var n int64
	for _, s := range q.segments {
		n += s.size + s.stateSize
	}
	return n
}

// entriesOf returns the messages of a segment, the oldest one first.
func entriesOf(s *segment) []*entry {
	return slices.SortedFunc(maps.Values(s.live), func(a, b *entry) int {
		if a.seq < b.seq {
			return -1
		}
		return 1
	})
}
