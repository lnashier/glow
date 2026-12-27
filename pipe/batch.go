package pipe

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lnashier/glow"
)

// ErrBadBatch is returned when [Batch], [BatchBy] or [MaxOpen] is used with a wrong value.
var ErrBadBatch = errors.New("bad batch")

// defaultMaxOpen is the number of batches BatchBy keeps open, unless MaxOpen is set.
const defaultMaxOpen = 1000

// KeyBatch is a batch of data points that have the same key.
type KeyBatch[K comparable, T any] struct {
	Key   K
	Items []T
}

// MaxOpen sets how many batches [BatchBy] can fill at the same time, 1000 by default.
func MaxOpen(n int) StepOpt {
	return func(s *step) {
		s.maxOpenSet = true
		s.maxOpen = n
	}
}

// Batch adds a step that groups data points, for example to store many of them at once.
//
// A batch is sent when it has size data points, when wait has passed since its first data point arrived, or when there
// is no more input. There is no time limit if wait is zero. Batches are never empty, and data stays in order.
//
// The last batch is dropped, like any other data in progress, if the run is ended without a grace period.
// With [Replicas], each replica makes its own batches.
//
// It is not a method, as Go doesn't allow a method of Stream[T] to return Stream[[]T].
func Batch[T any](s Stream[T], size int, wait time.Duration, opt ...StepOpt) Stream[[]T] {
	st := &step{}
	st.add = addBatches(s.p, st, size, wait,
		func(T) struct{} { return struct{}{} },
		func(b KeyBatch[struct{}, T], emit func(any)) { emit(b.Items) },
	)
	return Stream[[]T]{s.p, s.p.append("batch", st, opt, s.step)}
}

// BatchBy is like [Batch], but data points of a batch have the same key, for example the same customer or table.
//
// Each key has its own batch. To limit the memory, at most [MaxOpen] of them are filled at the same time.
// When one more is needed, the oldest one is sent before it is full.
//
// Data points with the same key stay in order. With [Replicas], each replica makes its own batches, so there can be more
// than one batch with the same key at the same time, and they can be sent out of order.
func BatchBy[T any, K comparable](s Stream[T], key func(in T) K, size int, wait time.Duration, opt ...StepOpt) Stream[KeyBatch[K, T]] {
	st := &step{maxOpen: defaultMaxOpen, keyed: true}
	st.add = addBatches(s.p, st, size, wait, key,
		func(b KeyBatch[K, T], emit func(any)) { emit(b) },
	)
	return Stream[KeyBatch[K, T]]{s.p, s.p.append("batch", st, opt, s.step)}
}

func addBatches[T any, K comparable](p *Pipeline, s *step, size int, wait time.Duration, key func(T) K, send func(KeyBatch[K, T], func(any))) func(string, *meter, ...glow.NodeOpt) error {
	return func(nodeKey string, m *meter, opt ...glow.NodeOpt) error {
		switch {
		case key == nil:
			return glow.ErrNodeFunctionMissing
		case size < 1:
			return fmt.Errorf("%w: size must be positive", ErrBadBatch)
		case wait < 0:
			return fmt.Errorf("%w: wait must not be negative", ErrBadBatch)
		}
		opt = append(opt, glow.Key(nodeKey), glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
			b := &batcher[K, T]{
				size: size,
				wait: wait,
				open: make(map[K]*list.Element),
				emit: func(b KeyBatch[K, T]) {
					m.emit(1, func() { send(b, emit) })
				},
				meter: m,
			}
			if s.keyed {
				b.maxOpen = s.maxOpen
			}
			b.run(ctx, in, key)
			return nil
		}))
		_, err := p.net.AddNode(opt...)
		return err
	}
}

// batcher fills batches of a single Node.
type batcher[K comparable, T any] struct {
	size    int
	wait    time.Duration
	maxOpen int // no limit if zero
	emit    func(KeyBatch[K, T])
	meter   *meter

	open  map[K]*list.Element // batches being filled
	order list.List           // the same batches, the oldest one first
}

type openBatch[K comparable, T any] struct {
	KeyBatch[K, T]
	begin time.Time // when the first data point arrived
}

func (b *batcher[K, T]) run(ctx context.Context, in <-chan any, key func(T) K) {
	var timer *time.Timer
	var timerOf *list.Element // the batch that timer is set for
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		// All batches wait for the same time, so the oldest one is always the first to be sent
		var timeout <-chan time.Time
		if oldest := b.order.Front(); oldest != nil && b.wait > 0 {
			if timerOf != oldest {
				d := time.Until(oldest.Value.(*openBatch[K, T]).begin.Add(b.wait))
				if timer == nil {
					timer = time.NewTimer(d)
				} else {
					timer.Reset(d)
				}
				timerOf = oldest
			}
			timeout = timer.C
		}

		b.meter.set(idle)
		select {
		case <-timeout:
			b.meter.set(busy)
			b.send(timerOf)
		case d, ok := <-in:
			if !ok {
				b.meter.set(busy)
				defer b.meter.set(idle)
				for b.order.Len() > 0 && ctx.Err() == nil {
					b.send(b.order.Front())
				}
				return
			}
			b.meter.received()
			// The type is right, unless it is nil of an interface type, and that is the zero value
			t, _ := d.(T)
			b.add(key(t), t)
		}
	}
}

func (b *batcher[K, T]) add(key K, data T) {
	e, ok := b.open[key]
	if !ok {
		if b.maxOpen > 0 && b.order.Len() == b.maxOpen {
			b.send(b.order.Front())
		}
		e = b.order.PushBack(&openBatch[K, T]{KeyBatch: KeyBatch[K, T]{Key: key}, begin: time.Now()})
		b.open[key] = e
	}
	batch := e.Value.(*openBatch[K, T])
	batch.Items = append(batch.Items, data)
	if len(batch.Items) == b.size {
		b.send(e)
	}
}

// send removes the batch, the next step owns it after that.
func (b *batcher[K, T]) send(e *list.Element) {
	batch := b.order.Remove(e).(*openBatch[K, T])
	delete(b.open, batch.Key)
	b.emit(batch.KeyBatch)
}
