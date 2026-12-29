package pipe

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/lnashier/glow"
)

// Take adds a step that passes on the first n items, and drops the rest.
//
// Steps that only Take was waiting for are not needed after that. They get no more items, and their [Read] is told to stop,
// so that endless input can end. Errors they return from then on are ignored. A step goes on as long as another branch
// needs it: one that ends with [Stream.Capture], [TryCapture], [Stream.Collect] or [Stream.Count], or a Take that is still
// waiting for items. The failed items of a [TryMap] don't keep it going, only its results do.
//
// A call in progress is not cut short, except in Read. The run ends after it returns.
//
// An item of [Consume] counts even if its source takes it back later, see [Delivery]. Fewer than n items get to the end then.
func (s Stream[T]) Take(n int, opt ...StepOpt) Stream[T] {
	var taken atomic.Int64
	st := &step{}
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		if n < 0 {
			return fmt.Errorf("%w: the number of Take must not be negative", ErrBadOption)
		}
		return addNode(s.p, key, m, func(ctx context.Context, in T, emit Emit[T]) error {
			i := taken.Add(1)
			if i == int64(n) {
				st.release()
			}
			if i > int64(n) {
				skip(ctx)
				return nil
			}
			emit(in)
			return nil
		}, opt)
	}
	st.begin = func() {
		taken.Store(0)
		if n == 0 {
			st.release()
		}
	}
	return Stream[T]{s.p, s.p.append("take", st, opt, s.step)}
}

// demand tells if the data of a step is still needed in the current run.
type demand struct {
	consumers atomic.Int64 // number of steps that still need the data
	released  atomic.Bool  // set when the step doesn't need its input anymore
	enough    chan struct{}
}

// expect prepares the steps for a new run.
func expect(steps []*step) {
	for _, s := range steps {
		s.demand.Store(&demand{enough: make(chan struct{})})
	}
	for _, s := range steps {
		if s.optional {
			continue
		}
		for _, up := range s.upstream {
			up.demand.Load().consumers.Add(1)
		}
	}
}

// release tells the upstream steps that this step doesn't need any more data.
func (s *step) release() {
	if s.optional || s.demand.Load().released.Swap(true) {
		return
	}
	for _, up := range s.upstream {
		if up.sink {
			// It has work to do even if nobody needs its data
			continue
		}
		if d := up.demand.Load(); d.consumers.Add(-1) == 0 {
			close(d.enough)
			up.release()
		}
	}
}

// enough returns a channel that is closed when nobody needs the data of the step anymore.
func (m *meter) enough() <-chan struct{} {
	if m == nil {
		return nil
	}
	return m.step.demand.Load().enough
}

// unneeded reports whether nobody needs the data of the step anymore.
func (m *meter) unneeded() bool {
	select {
	case <-m.enough():
		return true
	default:
		return false
	}
}
