package pipe

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/lnashier/glow"
)

// Failed is an item that could not be processed.
type Failed[T any] struct {
	Item     T
	Err      error
	Attempts int // number of times the function was called, or the item was delivered in case of [MaxDeliveries]
}

// Retry retries a failed call up to n times, waiting delay(1), delay(2) and so on before each retry.
// A nil delay retries immediately. See [Exponential] for a growing delay, and [Permanent] for errors not worth retrying.
//
// It works with [Stream.Map], [TryMap], [Stream.Capture] and [TryCapture], and with [Through], where it repeats a failed call of
// [Queue.Publish].
//
// What a failed attempt has emitted is dropped, so items are sent only after the function succeeds. The replica doesn't take
// another item until this one is done.
func Retry(n int, delay func(retry int) time.Duration) StepOpt {
	return func(s *step) {
		s.retry = true
		s.retries = n
		s.delay = delay
	}
}

// Exponential returns a delay for [Retry] and [Stream.Redeliver] that starts at first and doubles each time, up to most.
// Each delay is randomized between half of that and all of it, so that replicas don't retry at the same time.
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

// Permanent marks an error that trying again can't help. Return it from
//   - the function of a step, and [Retry] doesn't call it again for that item,
//   - [Queue.Publish], when a message can never be stored,
//   - [Limiter.Wait], to end the run instead of asking again.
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

func isPermanent(err error) bool {
	var permanent *permanentError
	return errors.As(err, &permanent) && !isFatal(err)
}

// attempt calls f until it succeeds or no retries are left, and returns the number of calls.
// It returns false if the run ends before that.
func (s *step) attempt(ctx context.Context, m *meter, f func() error) (int, bool, error) {
	for n := 1; ; n++ {
		if ok, err := s.allow(ctx, m); !ok {
			return n - 1, err != nil, err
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

// sleep returns false if ctx is done or enough is closed first.
func sleep(ctx context.Context, enough <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-enough:
		return false
	case <-timer.C:
		return true
	}
}

// sleep is like the function sleep, and counts the time as waiting.
func (m *meter) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil && !m.unneeded()
	}
	m.set(waiting)
	defer m.set(busy)
	return sleep(ctx, m.enough(), d)
}

// process calls the function of a Map or TryMap step, and returns the items it has emitted.
func process[In, Out any](ctx context.Context, s *step, m *meter, in In, f func(context.Context, In, Emit[Out]) error) ([]Out, int, bool, error) {
	var out []Out
	attempts, done, err := s.attempt(ctx, m, func() error {
		out = nil
		call := m.begin()
		err := f(ctx, in, func(data Out) bool {
			return m.keepFrom(call, func() { out = append(out, data) }) && ctx.Err() == nil && !m.unneeded()
		})
		m.end(ctx, call, err)
		return err
	})
	return out, attempts, done, err
}

// afterAttempts adds the number of attempts to an error that ends the run.
func afterAttempts(n int, err error) error {
	if err == nil || n <= 1 || isFatal(err) {
		return err
	}
	return fmt.Errorf("after %d attempts: %w", n, err)
}
