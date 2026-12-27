package pipe

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/lnashier/glow"
)

// ErrBadRetry is returned when [Retry] is used with a step that doesn't support it, or with a negative number.
var ErrBadRetry = errors.New("bad retry")

// Failed is a data point that could not be processed.
type Failed[T any] struct {
	Item     T
	Err      error
	Attempts int // number of times the function was called
}

// Retry calls the function of the step up to n more times for the same data point when it returns an error.
// It waits for the given delay before each retry, starting with retry 1. There is no delay if it is nil.
//
// It is supported by [Stream.Map], [TryMap], [Stream.Capture] and [TryCapture].
// Data emitted by a failed attempt is dropped, so data is sent only after the function returns.
// The step, or its replica, doesn't take another data point until this one is done.
//
// See [Permanent] for errors that should not be retried.
func Retry(n int, delay func(retry int) time.Duration) StepOpt {
	return func(s *step) {
		s.retry = true
		s.retries = n
		s.delay = delay
	}
}

// Exponential returns a delay for [Retry] that doubles every time, starting with first, and is never longer than most.
// The actual delay is random, between a half of it and all of it, so that replicas don't retry at the same time.
func Exponential(first, most time.Duration) func(retry int) time.Duration {
	return func(retry int) time.Duration {
		d := min(first, most)
		for i := 1; i < retry && d < most; i++ {
			if d > most/2 {
				d = most
			} else {
				d *= 2
			}
		}
		if d < 2 {
			return max(d, 0)
		}
		return d - rand.N(d/2+1)
	}
}

// Permanent marks an error that should not be retried.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err}
}

type permanentError struct {
	err error
}

func (e *permanentError) Error() string {
	return e.err.Error()
}

func (e *permanentError) Unwrap() error {
	return e.err
}

// attempt calls the function until it succeeds or there are no more retries, and returns the number of calls.
// It returns false if the run has ended before that.
func (s *step) attempt(ctx context.Context, m *meter, f func() error) (int, bool, error) {
	for n := 1; ; n++ {
		if !s.allow(ctx, m) {
			return n - 1, false, nil
		}
		if n > 1 {
			m.retried()
		}
		err := f()
		if err == nil || n > s.retries || errors.Is(err, glow.ErrNodeGoingAway) {
			return n, true, err
		}
		if permanent := (*permanentError)(nil); errors.As(err, &permanent) {
			return n, true, err
		}
		var delay time.Duration
		if s.delay != nil {
			delay = s.delay(n)
		}
		if !m.sleep(ctx, delay) {
			return n, false, err
		}
	}
}

// sleep returns false if ctx is done first.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// sleep is measured as waiting.
func (m *meter) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return sleep(ctx, d)
	}
	m.set(waiting)
	defer m.set(busy)
	return sleep(ctx, d)
}

// process calls the function of a step that is used with Map or TryMap, and returns the data it has emitted.
func process[In, Out any](ctx context.Context, s *step, m *meter, in In, f func(context.Context, In, Emit[Out]) error) ([]Out, int, bool, error) {
	var out []Out
	attempts, done, err := s.attempt(ctx, m, func() error {
		out = nil
		return f(ctx, in, func(data Out) bool {
			out = append(out, data)
			return ctx.Err() == nil
		})
	})
	return out, attempts, done, err
}

// afterAttempts adds the number of attempts to the error that ends the run.
func afterAttempts(n int, err error) error {
	if err == nil || n == 1 {
		return err
	}
	return fmt.Errorf("after %d attempts: %w", n, err)
}
