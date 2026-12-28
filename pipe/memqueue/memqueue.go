// Package memqueue has a [pipe.Queue] that keeps its messages in memory.
//
// Use it for tests, and to try out a pipeline. The messages are lost when the process ends, so it doesn't protect from a crash.
// It works with simulated time, see [testing/synctest].
package memqueue

import (
	"bytes"
	"context"
	"crypto/rand"
	"maps"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

// Queue keeps messages in memory. Create one with [New]. It is safe for concurrent use.
type Queue struct {
	max int

	mu     sync.Mutex // held only briefly
	stored int
	ready  []*entry
	wake   chan struct{} // closed when there is something in ready
}

var _ pipe.KeyedQueue = (*Queue)(nil)

type entry struct {
	message  pipe.Message
	attempts int
}

// Option configures a queue.
type Option func(*Queue)

// MaxMessages limits how many messages the queue keeps, including the ones in progress. Publish returns [pipe.ErrQueueFull]
// when there is no room for all of its messages, and stores none of them. By default, or if n is
// not positive, there is no limit.
func MaxMessages(n int) Option {
	return func(q *Queue) {
		q.max = n
	}
}

// New creates an empty queue.
func New(opt ...Option) *Queue {
	q := &Queue{wake: make(chan struct{})}
	for _, o := range opt {
		o(q)
	}
	return q
}

// Publish stores the messages. See [pipe.Queue].
func (q *Queue) Publish(ctx context.Context, messages ...pipe.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries := make([]*entry, len(messages))
	for i, m := range messages {
		if m.ID == "" {
			m.ID = rand.Text()
		}
		entries[i] = &entry{message: clone(m)}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.max > 0 && q.stored+len(entries) > q.max {
		return pipe.ErrQueueFull
	}
	q.stored += len(entries)
	q.add(entries...)
	return nil
}

// Receive delivers messages until ctx is done. See [pipe.Source]. When it is called more than once at the same time, each
// message goes to one of the callers.
func (q *Queue) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	for {
		e := q.next(ctx)
		if e == nil {
			return nil
		}
		if !emit(pipe.Delivery[pipe.Message]{
			Item:    clone(e.message),
			ID:      e.message.ID,
			Attempt: e.attempts,
			Ack: func(context.Context) error {
				q.mu.Lock()
				defer q.mu.Unlock()
				q.stored--
				return nil
			},
			Release: func(_ context.Context, r pipe.Redelivery) error {
				if r.After > 0 {
					time.AfterFunc(r.After, func() { q.release(e, r.Uncounted) })
					return nil
				}
				q.release(e, r.Uncounted)
				return nil
			},
		}) {
			q.release(e, true)
			return nil
		}
	}
}

// KeepsKeys returns true. All the messages are in one process, so the ones with the same key are too. See [pipe.KeyedQueue].
func (q *Queue) KeepsKeys() bool {
	return true
}

// Len returns the number of messages in the queue, including the ones in progress.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.stored
}

// next waits for a message. It returns nil if ctx is done first.
func (q *Queue) next(ctx context.Context) *entry {
	for ctx.Err() == nil {
		q.mu.Lock()
		if len(q.ready) > 0 {
			e := q.ready[0]
			q.ready[0] = nil
			q.ready = q.ready[1:]
			e.attempts++
			q.mu.Unlock()
			return e
		}
		wake := q.wake
		q.mu.Unlock()

		select {
		case <-wake:
		case <-ctx.Done():
		}
	}
	return nil
}

func (q *Queue) release(e *entry, uncounted bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if uncounted {
		e.attempts--
	}
	q.add(e)
}

// add makes the messages ready to be delivered. The caller must hold the lock.
func (q *Queue) add(e ...*entry) {
	if len(e) == 0 {
		return
	}
	q.ready = append(q.ready, e...)
	close(q.wake)
	q.wake = make(chan struct{})
}

// clone makes a copy, so that the queue and its users can't change each other's data.
func clone(m pipe.Message) pipe.Message {
	m.Body = bytes.Clone(m.Body)
	m.Headers = maps.Clone(m.Headers)
	return m
}
