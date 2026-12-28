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

// ErrBadRate is returned when [Rate] or [RateLimiter] is used with a step that doesn't support it, or with a wrong value.
var ErrBadRate = errors.New("bad rate")

// Rate limits the step to n calls in any period of length per. Further calls wait for their turn.
//
// All replicas share the limit, and retries count too. The first n calls start right away; to spread calls evenly, use a
// shorter period. Pass the same option to several steps to share one limit. A step can have more than one limit.
// To share a limit between processes, see [RateLimiter].
//
// It works with [Stream.Map], [TryMap], [Stream.Capture] and [TryCapture].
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

// limiter allows n calls in any period of length per.
type limiter struct {
	id  int64
	n   int
	per time.Duration

	mu    sync.Mutex  // held only briefly, never while waiting
	calls []time.Time // the last n calls
	next  int         // the oldest call, once there are n of them
}

// allow waits until the function may be called. It returns false if the run ends before that.
func (s *step) allow(ctx context.Context, m *meter) (bool, error) {
	if ok, err := s.ask(ctx, m); !ok {
		return false, err
	}
	if len(s.limits) == 0 {
		return true, nil
	}
	for {
		d := s.reserve()
		if d <= 0 {
			return ctx.Err() == nil, nil
		}
		// Another replica could be faster, so it may take more than one wait
		if !m.sleep(ctx, d) {
			return false, nil
		}
	}
}

// reserve records a call if all limits allow it now. Otherwise, it returns how long to wait.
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
