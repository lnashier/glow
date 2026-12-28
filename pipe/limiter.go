package pipe

import (
	"context"
	"errors"
	"time"
)

// Limiter decides when a call may start. Bring your own to share a limit between processes, and use it with [RateBy].
//
// Package [github.com/lnashier/glow/pipe/limitertest] has tests for limiters.
type Limiter interface {
	// Wait returns nil when the call may start. It counts the call. It returns an error if ctx is done first, or if it can't
	// find out, for example because a server is down. It must be safe for concurrent use.
	Wait(ctx context.Context) error
}

const (
	limiterWaitFirst, limiterWaitMost = 10 * time.Millisecond, 5 * time.Second
)

// RateBy limits the calls of a step like [Rate], but asks a limiter that you bring, for example one that is shared by several
// machines. All replicas and retries ask it before each call.
//
// If the limiter returns an error, the step waits and asks again, with a growing delay, until it gets an answer or the run ends.
// This is not a failure of the item, and doesn't use up retries. An error marked with [Permanent] ends the run.
//
// With Rate at the same step, a call waits for the limiter first. So it can start a little later than the limiter thinks.
func RateBy(l Limiter) StepOpt {
	return func(s *step) {
		s.limiters = append(s.limiters, l)
	}
}

// fatalError ends the run, also in steps that set failed items aside. The item is not to blame.
type fatalError struct {
	err error
}

func (e *fatalError) Error() string {
	return e.err.Error()
}

func (e *fatalError) Unwrap() error {
	return e.err
}

func isFatal(err error) bool {
	var fatal *fatalError
	return errors.As(err, &fatal)
}

// ask waits for the limiters of the step. It returns false if the run ends before that.
func (s *step) ask(ctx context.Context, m *meter) (bool, error) {
	if len(s.limiters) == 0 {
		return true, nil
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-m.enough():
			cancel()
		case <-waitCtx.Done():
		}
	}()
	m.set(waiting)
	defer m.set(busy)
	delay := Exponential(limiterWaitFirst, limiterWaitMost)
	for _, l := range s.limiters {
		for failures := 1; ; failures++ {
			err := l.Wait(waitCtx)
			if waitCtx.Err() != nil {
				return false, nil
			}
			if err == nil {
				break
			}
			m.limiterHasFailed()
			if permanent := (*permanentError)(nil); errors.As(err, &permanent) {
				return false, &fatalError{err}
			}
			if !sleep(waitCtx, nil, delay(failures)) {
				return false, nil
			}
		}
	}
	return true, nil
}
