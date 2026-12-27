package pipe

import (
	"context"
	"errors"
	"time"

	"github.com/lnashier/glow"
)

// ErrBadBatch is returned when [Batch] is used with a size less than one, or a negative wait.
var ErrBadBatch = errors.New("batch size must be positive and wait must not be negative")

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
	return Stream[[]T]{s.p, s.p.append("batch", &step{
		add: func(key string, opt ...glow.NodeOpt) error {
			if size < 1 || wait < 0 {
				return ErrBadBatch
			}
			opt = append(opt, glow.Key(key), glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
				batch(ctx, in, size, wait, func(data []T) {
					emit(data)
				})
				return nil
			}))
			_, err := s.p.net.AddNode(opt...)
			return err
		},
	}, opt, s.step)}
}

func batch[T any](ctx context.Context, in <-chan any, size int, wait time.Duration, emit func([]T)) {
	var data []T
	var timer *time.Timer
	var timeout <-chan time.Time // nil unless a batch is waiting for more data

	flush := func() {
		if timer != nil {
			timer.Stop()
		}
		timeout = nil
		// The next step owns the batch now
		full := data
		data = nil
		emit(full)
	}

	for {
		select {
		case <-timeout:
			flush()
		case d, ok := <-in:
			if !ok {
				if len(data) > 0 && ctx.Err() == nil {
					flush()
				}
				return
			}
			// The type is right, unless it is nil of an interface type, and that is the zero value
			t, _ := d.(T)
			data = append(data, t)
			switch {
			case len(data) == size:
				flush()
			case len(data) == 1 && wait > 0:
				timer = time.NewTimer(wait)
				timeout = timer.C
			}
		}
	}
}
