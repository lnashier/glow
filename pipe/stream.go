package pipe

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/typed"
)

// Stream is the data sent by a step. It is made by [Read], [Merge] or another Stream.
type Stream[T any] struct {
	p    *Pipeline
	step *step
}

// Read adds a step that produces data. The function is called once, and the step is done when it returns.
// It should return when its context is done, or emit returns false.
//
// With [Replicas], the function is called once for each replica, and data of all the replicas is sent.
func Read[T any](p *Pipeline, f func(ctx context.Context, emit Emit[T]) error, opt ...StepOpt) Stream[T] {
	return Stream[T]{p, p.append("read", &step{
		add: func(key string, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			_, err := typed.AddSource(p.net, key, func(ctx context.Context, emit Emit[T]) error {
				return wrap(key, f(ctx, emit))
			}, opt...)
			return err
		},
	}, opt)}
}

// Merge joins streams of the same type. Data of the same Stream stays in order, there is no order between streams.
func Merge[T any](first Stream[T], more ...Stream[T]) Stream[T] {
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
		add: func(key string, opt ...glow.NodeOpt) error {
			if err != nil {
				return err
			}
			return addNode(p, key, func(_ context.Context, in T, emit Emit[T]) error {
				emit(in)
				return nil
			}, opt)
		},
	}, nil, upstream...)}
}

// Map adds a step that emits zero or more data points, of any type, for every data point it receives.
func (s Stream[T]) Map[Out any](f func(ctx context.Context, in T, emit Emit[Out]) error, opt ...StepOpt) Stream[Out] {
	return Stream[Out]{s.p, s.p.append("map", &step{
		add: func(key string, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			return addNode(s.p, key, f, opt)
		},
	}, opt, s.step)}
}

// Filter adds a step that keeps only the data points for which the function returns true.
func (s Stream[T]) Filter(f func(in T) bool, opt ...StepOpt) Stream[T] {
	return Stream[T]{s.p, s.p.append("filter", &step{
		add: func(key string, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			return addNode(s.p, key, func(_ context.Context, in T, emit Emit[T]) error {
				if f(in) {
					emit(in)
				}
				return nil
			}, opt)
		},
	}, opt, s.step)}
}

// Peek adds a step that observes the data without changing it, for example for logging.
func (s Stream[T]) Peek(f func(in T), opt ...StepOpt) Stream[T] {
	return Stream[T]{s.p, s.p.append("peek", &step{
		add: func(key string, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			return addNode(s.p, key, func(_ context.Context, in T, emit Emit[T]) error {
				f(in)
				emit(in)
				return nil
			}, opt)
		},
	}, opt, s.step)}
}

// Capture adds a step that consumes the data, for example to store it. It ends the Stream.
func (s Stream[T]) Capture(f func(ctx context.Context, in T) error, opt ...StepOpt) {
	s.p.append("capture", &step{
		terminal: true,
		add: func(key string, opt ...glow.NodeOpt) error {
			if f == nil {
				return glow.ErrNodeFunctionMissing
			}
			return addSink(s.p, key, f, opt)
		},
	}, opt, s.step)
}

// Collect adds a step that gathers all the data in the order it arrives. It ends the Stream.
func (s Stream[T]) Collect(opt ...StepOpt) *Result[[]T] {
	var mu sync.Mutex
	var data []T
	r := &Result[[]T]{}
	s.p.append("collect", &step{
		terminal: true,
		add: func(key string, opt ...glow.NodeOpt) error {
			return addSink(s.p, key, func(_ context.Context, in T) error {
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

// Count adds a step that counts the data points. It ends the Stream.
func (s Stream[T]) Count(opt ...StepOpt) *Result[int] {
	var count atomic.Int64
	r := &Result[int]{}
	s.p.append("count", &step{
		terminal: true,
		add: func(key string, opt ...glow.NodeOpt) error {
			return addSink(s.p, key, func(context.Context, T) error {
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

// Result is a value computed by the [Pipeline].
type Result[T any] struct {
	value atomic.Pointer[T]
}

// Value returns the result of the last run.
// It returns the zero value if the Pipeline is still running, or the last run returned an error.
func (r *Result[T]) Value() T {
	if v := r.value.Load(); v != nil {
		return *v
	}
	var zero T
	return zero
}

func addNode[In, Out any](p *Pipeline, key string, f func(context.Context, In, Emit[Out]) error, opt []glow.NodeOpt) error {
	var turn turn
	_, err := typed.AddNode(p.net, key, func(ctx context.Context, in In, emit Emit[Out]) error {
		return turn.take(ctx, key, func() error {
			return f(ctx, in, emit)
		})
	}, opt...)
	return err
}

func addSink[In any](p *Pipeline, key string, f func(context.Context, In) error, opt []glow.NodeOpt) error {
	var turn turn
	_, err := typed.AddSink(p.net, key, func(ctx context.Context, in In) error {
		return turn.take(ctx, key, func() error {
			return f(ctx, in)
		})
	}, opt...)
	return err
}

// turn makes sure that the function of a Node is called for one data point at a time.
// The Network calls it concurrently when the Node has more than one ingress Link.
type turn struct {
	mu sync.Mutex
}

// take waits for the turn and calls the function. Steps never form a loop, so the turn always comes.
func (t *turn) take(ctx context.Context, key string, f func() error) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if ctx.Err() != nil {
		// The run has ended while waiting
		return nil
	}
	return wrap(key, f())
}

// wrap adds the key of the failed Node to the error.
func wrap(key string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", key, err)
}
