package pipe

import (
	"container/list"
	"context"
	"fmt"
	"time"

	"github.com/lnashier/glow"
)

// defaultMaxOpen is how many batches BatchBy keeps open unless MaxOpen is set.
const defaultMaxOpen = 1000

// KeyBatch is a batch of items with the same key.
type KeyBatch[K comparable, T any] struct {
	Key   K
	Items []T
}

// MaxOpen sets how many batches [BatchBy] keeps open at the same time, 1000 by default.
func MaxOpen(n int) StepOpt {
	return func(s *step) {
		s.maxOpenSet = true
		s.maxOpen = n
	}
}

// Batch adds a step that groups items, for example to store many of them with one call.
//
// A batch is sent when it has size items, when wait has passed since its first item arrived, or when the input ends. A wait
// of zero means no time limit, which is not allowed after [Consume]. Batches are never empty, and items stay in order.
//
// When the run is stopped without a grace period, the unfinished batch is dropped. With [Replicas], each replica fills its
// own batches.
//
// Batch is a function because Go doesn't allow a method of Stream[T] to return Stream[[]T].
func Batch[T any](s Stream[T], size int, wait time.Duration, opt ...StepOpt) Stream[[]T] {
	st := &step{}
	st.batches, st.endless = true, wait == 0
	st.add = addBatches(s.p, st, size, wait,
		func(T) struct{} { return struct{}{} },
		func(b KeyBatch[struct{}, T], emit func(any)) { emit(b.Items) },
	)
	return Stream[[]T]{s.p, s.p.append("batch", st, opt, s.step)}
}

// BatchBy is like [Batch], but fills a separate batch for each key, for example for each customer or table.
//
// At most [MaxOpen] batches are open at the same time. When one more is needed, the oldest one is sent early.
//
// Keys are compared like map keys. NaN is never equal to another key, so each one gets its own batch.
//
// Items with the same key stay in order, unless the step has [Replicas]: each replica fills its own batches.
func BatchBy[T any, K comparable](s Stream[T], key func(in T) K, size int, wait time.Duration, opt ...StepOpt) Stream[KeyBatch[K, T]] {
	st := &step{maxOpen: defaultMaxOpen, keyed: true}
	st.batches, st.endless = true, wait == 0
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
			return fmt.Errorf("%w: the size of a batch must be positive", ErrBadOption)
		case wait < 0:
			return fmt.Errorf("%w: the wait of a batch must not be negative", ErrBadOption)
		}
		opt = append(opt, glow.Key(nodeKey), glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
			if s.tracked && trackedOf(ctx) == nil {
				return errLostContext
			}
			b := &batcher[K, T]{
				size:    size,
				wait:    wait,
				open:    make(map[K]*list.Element),
				tracked: s.tracked,
				emit: func(b KeyBatch[K, T], tickets []*ticket) {
					m.emit(1, func() {
						if len(tickets) == 0 {
							send(b, emit)
							return
						}
						trackedOf(ctx).sendBatch(tickets, func() { send(b, emit) })
					})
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

// batcher fills the batches of one node.
type batcher[K comparable, T any] struct {
	size    int
	wait    time.Duration
	maxOpen int  // no limit if zero
	tracked bool // set if items can have tickets
	emit    func(KeyBatch[K, T], []*ticket)
	meter   *meter

	open  map[K]*list.Element // batches being filled
	order list.List           // the same batches, the oldest one first
}

type openBatch[K comparable, T any] struct {
	KeyBatch[K, T]
	begin   time.Time // when the first item arrived
	tickets []*ticket // one for each item if tracked, nil if the item doesn't come from Consume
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
			data, origin := open(d)
			if origin != nil && origin.gone() {
				origin.lose()
				continue
			}
			t, _ := data.(T)
			b.add(key(t), t, origin)
		}
	}
}

func (b *batcher[K, T]) add(key K, data T, origin *origin) {
	e, ok := b.open[key]
	if !ok {
		if b.maxOpen > 0 && b.order.Len() == b.maxOpen {
			b.send(b.order.Front())
		}
		e = b.order.PushBack(&openBatch[K, T]{KeyBatch: KeyBatch[K, T]{Key: key}, begin: time.Now()})
		if key == key {
			// NaN is not equal to itself, so it could not be deleted from the map. Each one gets its own batch.
			b.open[key] = e
		}
	}
	batch := e.Value.(*openBatch[K, T])
	batch.Items = append(batch.Items, data)
	if b.tracked {
		var t *ticket
		if origin != nil {
			t = origin.ticket
		}
		batch.tickets = append(batch.tickets, t)
	}
	if len(batch.Items) == b.size {
		b.send(e)
	}
}

// send removes the batch and emits it. The next step owns it from then on. Items that were taken back by their source meanwhile
// are left out.
func (b *batcher[K, T]) send(e *list.Element) {
	batch := b.order.Remove(e).(*openBatch[K, T])
	delete(b.open, batch.Key)
	if !b.tracked {
		b.emit(batch.KeyBatch, nil)
		return
	}
	items, tickets := batch.Items[:0], batch.tickets[:0]
	for i, t := range batch.tickets {
		if t != nil && t.gone() {
			t.lose()
			continue
		}
		items = append(items, batch.Items[i])
		if t != nil {
			tickets = append(tickets, t)
		}
	}
	clear(batch.Items[len(items):])
	batch.Items = items
	if len(items) > 0 {
		b.emit(batch.KeyBatch, tickets)
	}
}
