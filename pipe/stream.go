package pipe

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/typed"
)

// Stream is the output of a step. Use it to add the next steps.
type Stream[T any] struct {
	p    *Pipeline
	step *step
}

// Read adds a step that produces data. f is called once, and the step is done when f returns.
//
// f must return when emit returns false or its context is done, otherwise the pipeline can't stop. With [Replicas], f is
// called once for each replica.
func Read[T any](p *Pipeline, f func(ctx context.Context, emit Emit[T]) error, opt ...StepOpt) Stream[T] {
	return Stream[T]{p, p.append("read", &step{
		add: func(key string, m *meter, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			_, err := typed.AddSource(p.net, key, func(ctx context.Context, emit Emit[T]) error {
				m.set(busy)
				defer m.set(idle)

				readCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				go func() {
					select {
					case <-m.enough():
						cancel()
					case <-readCtx.Done():
					}
				}()
				err := sending(ctx, m, emit, func(emit Emit[T]) error {
					return f(readCtx, emit)
				})
				if m.unneeded() {
					// It was told to stop, that is not a failure
					return nil
				}
				return err
			}, opt...)
			return err
		},
	}, opt)}
}

// Merge joins streams of the same type. Items of one stream stay in order, but there is no order between streams.
// If a stream is given more than once, its items are sent that many times.
func Merge[T any](first Stream[T], more ...Stream[T]) Stream[T] {
	return merge(nil, first, more)
}

// MergeAs is like [Merge], with a key for the step. [Key] can't be used with Merge, as it only accepts streams.
func MergeAs[T any](key string, first Stream[T], more ...Stream[T]) Stream[T] {
	return merge([]StepOpt{Key(key)}, first, more)
}

func merge[T any](opt []StepOpt, first Stream[T], more []Stream[T]) Stream[T] {
	p := first.p
	upstream := []*step{first.step}
	var err error
	for _, s := range more {
		if s.p != p {
			err = ErrOtherPipeline
			continue
		}
		upstream = append(upstream, s.step)
	}
	return Stream[T]{p, p.append("merge", &step{
		add: func(key string, m *meter, opt ...glow.NodeOpt) error {
			if err != nil {
				return err
			}
			return addNode(p, key, m, func(_ context.Context, in T, emit Emit[T]) error {
				emit(in)
				return nil
			}, opt)
		},
	}, opt, upstream...)}
}

// Map adds a step that emits zero or more items, of any type, for each item it receives.
//
// An error ends the run. Use [Retry] to try again, or [TryMap] to go on without the item.
func (s Stream[T]) Map[Out any](f func(ctx context.Context, in T, emit Emit[Out]) error, opt ...StepOpt) Stream[Out] {
	st := &step{callable: true}
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		if f == nil {
			return glow.ErrNodeFunctionMissing
		}
		if st.retries == 0 {
			return addTryNode(s.p, key, m, func(ctx context.Context, in T, emit Emit[Out]) error {
				if ok, err := st.allow(ctx, m); !ok {
					return err
				}
				return sending(ctx, m, emit, func(emit Emit[Out]) error {
					return f(ctx, in, emit)
				})
			}, opt)
		}
		return addNode(s.p, key, m, func(ctx context.Context, in T, emit Emit[Out]) error {
			out, attempts, done, err := process(ctx, st, m, in, f)
			if !done {
				return nil
			}
			if err != nil {
				return afterAttempts(attempts, err)
			}
			emitAll(out, emit)
			return nil
		}, opt)
	}
	s.p.append("map", st, opt, s.step)
	st.makes = st.key
	return Stream[Out]{s.p, st}
}

// TryMap is like [Stream.Map], but an error doesn't end the run. It returns the items emitted by f, and the items for which f
// still failed after all the retries. Both streams must be used.
//
// What f emits is sent only after it succeeds, and dropped if it fails. When the run ends early, items in progress are in
// neither stream.
//
// TryMap is a function because Go doesn't allow a method of Stream[T] to return Stream[Failed[T]].
func TryMap[T, Out any](s Stream[T], f func(ctx context.Context, in T, emit Emit[Out]) error, opt ...StepOpt) (Stream[Out], Stream[Failed[T]]) {
	st := &step{callable: true}
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		if f == nil {
			return glow.ErrNodeFunctionMissing
		}
		return addTryNode(s.p, key, m, func(ctx context.Context, in T, emit Emit[outcome[T, Out]]) error {
			out, attempts, done, err := process(ctx, st, m, in, f)
			switch {
			case errors.Is(err, glow.ErrNodeGoingAway), isFatal(err):
				return err
			case !done || err != nil && ctx.Err() != nil:
				return nil
			case err != nil:
				m.gaveUp()
				m.emit(0, func() { emit(outcome[T, Out]{failed: &Failed[T]{Item: in, Err: err, Attempts: attempts}}) })
			case len(out) > 0:
				m.emit(len(out), func() { emit(outcome[T, Out]{data: out}) })
			}
			return nil
		}, opt)
	}
	s.p.append("map", st, opt, s.step)
	ok, failed := split[T, Out](s.p, st)
	ok.step.makes = st.key
	return ok, failed
}

// split adds the two streams of a step that emits outcomes.
func split[T, Out any](p *Pipeline, st *step) (Stream[Out], Stream[Failed[T]]) {
	// Only the results count as needed, see Take
	ok := p.appendPart("ok", &step{add: func(key string, m *meter, opt ...glow.NodeOpt) error {
		return addNode(p, key, m, func(ctx context.Context, in outcome[T, Out], emit Emit[Out]) error {
			if len(in.data) == 0 {
				skip(ctx) // the other node has the work
			}
			emitAll(in.data, emit)
			return nil
		}, opt)
	}}, st)
	failed := p.appendPart("failed", &step{optional: true, add: func(key string, m *meter, opt ...glow.NodeOpt) error {
		return addNode(p, key, m, func(ctx context.Context, in outcome[T, Out], emit Emit[Failed[T]]) error {
			if in.failed == nil {
				skip(ctx) // the other node has the work
				return nil
			}
			emit(*in.failed)
			return nil
		}, opt)
	}}, st)
	return Stream[Out]{p, ok}, Stream[Failed[T]]{p, failed}
}

// outcome is the result of TryMap for one item.
type outcome[In, Out any] struct {
	data   []Out
	failed *Failed[In]
}

func emitAll[T any](data []T, emit Emit[T]) {
	for _, d := range data {
		emit(d)
	}
}

// Filter adds a step that keeps the items for which f returns true.
func (s Stream[T]) Filter(f func(in T) bool, opt ...StepOpt) Stream[T] {
	return Stream[T]{s.p, s.p.append("filter", &step{
		add: func(key string, m *meter, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			return addNode(s.p, key, m, func(_ context.Context, in T, emit Emit[T]) error {
				if f(in) {
					emit(in)
				}
				return nil
			}, opt)
		},
	}, opt, s.step)}
}

// Peek adds a step that calls f for each item and passes the item on, for example for logging.
func (s Stream[T]) Peek(f func(in T), opt ...StepOpt) Stream[T] {
	return Stream[T]{s.p, s.p.append("peek", &step{
		add: func(key string, m *meter, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			return addNode(s.p, key, m, func(_ context.Context, in T, emit Emit[T]) error {
				f(in)
				emit(in)
				return nil
			}, opt)
		},
	}, opt, s.step)}
}

// Capture adds a step that consumes the items, for example to store them. It ends the stream.
//
// An error ends the run. Use [Retry] to try again, or [TryCapture] to go on without the item.
func (s Stream[T]) Capture(f func(ctx context.Context, in T) error, opt ...StepOpt) {
	st := &step{callable: true, terminal: true}
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		if f == nil {
			return glow.ErrNodeFunctionMissing
		}
		return addSink(s.p, key, m, func(ctx context.Context, in T) error {
			attempts, done, err := st.attempt(ctx, m, func() error {
				return f(ctx, in)
			})
			if !done {
				return nil
			}
			return afterAttempts(attempts, err)
		}, opt)
	}
	s.p.append("capture", st, opt, s.step)
}

// TryCapture is like [Stream.Capture], but an error doesn't end the run. It returns the items for which f still failed after
// all the retries.
//
// When the run ends early, items in progress are not returned.
func TryCapture[T any](s Stream[T], f func(ctx context.Context, in T) error, opt ...StepOpt) Stream[Failed[T]] {
	st := &step{callable: true, sink: true}
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		if f == nil {
			return glow.ErrNodeFunctionMissing
		}
		return addTryNode(s.p, key, m, func(ctx context.Context, in T, emit Emit[Failed[T]]) error {
			attempts, done, err := st.attempt(ctx, m, func() error {
				return f(ctx, in)
			})
			switch {
			case errors.Is(err, glow.ErrNodeGoingAway), isFatal(err):
				return err
			case done && err != nil && ctx.Err() == nil:
				m.gaveUp()
				m.emit(0, func() { emit(Failed[T]{Item: in, Err: err, Attempts: attempts}) })
			}
			return nil
		}, opt)
	}
	return Stream[Failed[T]]{s.p, s.p.append("capture", st, opt, s.step)}
}

// Collect adds a step that gathers all items in the order they arrive. It ends the stream.
// Items stay in memory until the run ends, so don't use it for endless input.
func (s Stream[T]) Collect(opt ...StepOpt) *Result[[]T] {
	var mu sync.Mutex
	var data []T
	r := &Result[[]T]{}
	s.p.append("collect", &step{
		terminal: true,
		add: func(key string, m *meter, opt ...glow.NodeOpt) error {
			return addSink(s.p, key, m, func(_ context.Context, in T) error {
				mu.Lock()
				defer mu.Unlock()
				data = append(data, in)
				return nil
			}, opt)
		},
		begin: func() {
			data = nil
			r.value.Store(nil)
		},
		complete: func() {
			// data is handed over, the next run starts with a new slice
			all := data
			r.value.Store(&all)
		},
	}, opt, s.step)
	return r
}

// Count adds a step that counts the items. It ends the stream.
func (s Stream[T]) Count(opt ...StepOpt) *Result[int] {
	var count atomic.Int64
	r := &Result[int]{}
	s.p.append("count", &step{
		terminal: true,
		add: func(key string, m *meter, opt ...glow.NodeOpt) error {
			return addSink(s.p, key, m, func(context.Context, T) error {
				count.Add(1)
				return nil
			}, opt)
		},
		begin: func() {
			count.Store(0)
			r.value.Store(nil)
		},
		complete: func() {
			n := int(count.Load())
			r.value.Store(&n)
		},
	}, opt, s.step)
	return r
}

// Result is a value computed by a run of the pipeline.
type Result[T any] struct {
	value atomic.Pointer[T]
}

// Value returns the result of the last run. It returns the zero value while the pipeline is running, and after a run that
// returned an error. Use [Result.Get] to tell that apart from a result that is zero.
func (r *Result[T]) Value() T {
	v, _ := r.Get()
	return v
}

// Get returns the result of the last run, and whether there is one. There is none before the first run, while the pipeline
// is running, and after a run that returned an error.
func (r *Result[T]) Get() (T, bool) {
	if v := r.value.Load(); v != nil {
		return *v, true
	}
	var zero T
	return zero, false
}

func addNode[In, Out any](p *Pipeline, key string, m *meter, f func(context.Context, In, Emit[Out]) error, opt []glow.NodeOpt) error {
	return addTryNode(p, key, m, func(ctx context.Context, in In, emit Emit[Out]) error {
		return f(ctx, in, metered(m, emit))
	}, opt)
}

// addTryNode is like addNode, but f measures its emits itself.
func addTryNode[In, Out any](p *Pipeline, key string, m *meter, f func(context.Context, In, Emit[Out]) error, opt []glow.NodeOpt) error {
	turn := make(turn, 1)
	_, err := typed.AddNode(p.net, key, func(ctx context.Context, in In, emit Emit[Out]) error {
		return turn.take(ctx, m, func() error {
			return f(ctx, in, emit)
		})
	}, opt...)
	return err
}

func addSink[In any](p *Pipeline, key string, m *meter, f func(context.Context, In) error, opt []glow.NodeOpt) error {
	turn := make(turn, 1)
	_, err := typed.AddSink(p.net, key, func(ctx context.Context, in In) error {
		return turn.take(ctx, m, func() error {
			return f(ctx, in)
		})
	}, opt...)
	return err
}

// turn makes sure that the function of a node is called for one item at a time.
// The network calls it concurrently when the node has more than one incoming link.
// It is a channel, not a mutex, so that pipelines work with simulated time, see [testing/synctest].
type turn chan struct{}

// take waits for the turn and calls f. Steps never form a cycle, so the turn always comes.
func (t turn) take(ctx context.Context, m *meter, f func() error) error {
	select {
	case t <- struct{}{}:
	case <-ctx.Done():
		return nil
	}
	defer func() { <-t }()

	if ctx.Err() != nil || m.unneeded() {
		// The run has ended while waiting, or the item is not needed
		skip(ctx)
		return nil
	}
	m.received()
	defer m.set(idle)
	err := f()
	if m.unneeded() {
		// The function may have returned only because of that
		skip(ctx)
	}
	if err != nil && !errors.Is(err, glow.ErrNodeGoingAway) && m.unneeded() {
		return nil
	}
	if err != nil && !errors.Is(err, glow.ErrNodeGoingAway) && !isFatal(err) && ctx.Err() == nil {
		m.gaveUp()
	}
	return err
}
