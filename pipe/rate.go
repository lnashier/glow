package pipe

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ErrBadRate is returned when [Rate] is used with a step that doesn't support it, or with values that are not positive.
var ErrBadRate = errors.New("bad rate")

// Rate limits the calls of the function of the step to n in any period of the given length. Other calls wait.
//
// The limit is shared by all the replicas, and retries count too. The first n calls are made right away. Use a shorter
// period to spread them evenly. If the same option is used for more than one step, they share the limit.
// A step can have more than one limit.
//
// It is supported by [Stream.Map], [TryMap], [Stream.Capture] and [TryCapture].
func Rate(n int, per time.Duration) StepOpt {
	l := &limiter{id: limiters.Add(1), n: n, per: per}
	return func(s *step) {
		if !slices.Contains(s.limits, l) {
			s.limits = append(s.limits, l)
		}
		// Limits are always locked in the same order, as they can be shared with other steps
		slices.SortFunc(s.limits, func(a, b *limiter) int {
			return cmp.Compare(a.id, b.id)
		})
	}
}

// limiters is the number of limiters created so far.
var limiters atomic.Int64

// limiter allows n calls in any period.
type limiter struct {
	id  int64
	n   int
	per time.Duration

	mu    sync.Mutex  // held only briefly, never while waiting
	calls []time.Time // the last n calls
	next  int         // the oldest call, once there are n of them
}

// allow waits until the function can be called. It returns false if the run has ended before that.
func (s *step) allow(ctx context.Context, m *meter) bool {
	if len(s.limits) == 0 {
		return true
	}
	for {
		d := s.reserve()
		if d <= 0 {
			return ctx.Err() == nil
		}
		// Another replica could be faster, so it may take more than one wait
		if !m.sleep(ctx, d) {
			return false
		}
	}
}

// reserve records the call if all the limits allow it now. Otherwise, it returns the time to wait.
func (s *step) reserve() time.Duration {
	for _, l := range s.limits {
		l.mu.Lock()
		defer l.mu.Unlock()
	}
	now := time.Now()
	var d time.Duration
	for _, l := range s.limits {
		if len(l.calls) == l.n {
			d = max(d, l.calls[l.next].Add(l.per).Sub(now))
		}
	}
	if d > 0 {
		return d
	}
	for _, l := range s.limits {
		if len(l.calls) < l.n {
			l.calls = append(l.calls, now)
			continue
		}
		l.calls[l.next] = now
		l.next = (l.next + 1) % l.n
	}
	return 0
}
