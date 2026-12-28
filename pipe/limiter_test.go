package pipe_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// limiterFunc is a Limiter made of a function.
type limiterFunc func(ctx context.Context) error

func (f limiterFunc) Wait(ctx context.Context) error { return f(ctx) }

func TestRateLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// One call each second, for retries too. The limiter is down for a while, and that must not fail an item.
		var mu sync.Mutex
		begin := time.Now()
		next := begin
		limiter := limiterFunc(func(ctx context.Context) error {
			if up := time.Since(begin); up > 3*time.Second && up < 60*time.Second {
				return errors.New("limiter is down")
			}
			mu.Lock()
			next = later(next.Add(time.Second), time.Now())
			d := time.Until(next)
			mu.Unlock()
			select {
			case <-time.After(d):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		var calls []time.Time
		p := pipe.New()
		ok, failed := pipe.TryMap(pipe.Read(p, numbers(10)), func(_ context.Context, n int, emit pipe.Emit[int]) error {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, time.Now())
			if len(calls)%3 == 0 {
				return errors.New("try again")
			}
			emit(n)
			return nil
		}, pipe.RateLimiter(limiter), pipe.Retry(5, nil), pipe.Replicas(4), pipe.Key("call"))
		count, failures := ok.Count(), failed.Count()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if count.Value() != 10 || failures.Value() != 0 {
			t.Errorf("got %d items and %d failed ones", count.Value(), failures.Value())
		}
		for i := 1; i < len(calls); i++ {
			if d := calls[i].Sub(calls[i-1]); d < time.Second {
				t.Errorf("call %d came %s after the one before it", i, d)
			}
		}
		s := p.Stats()[1]
		if s.LimiterFailed == 0 || s.LimiterFailed > 100 || s.Waiting < 50*time.Second || s.Busy != 0 || s.Failed != 0 {
			t.Errorf("got %+v", s)
		}
	})
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func TestRateLimiterPermanent(t *testing.T) {
	errPassword := errors.New("wrong password")
	limiter := limiterFunc(func(context.Context) error { return pipe.Permanent(errPassword) })
	key := pipe.Key("call")
	for name, build := range map[string]func(s pipe.Stream[int]){
		"Map": func(s pipe.Stream[int]) { s.Map(same, pipe.RateLimiter(limiter), key).Capture(ignore) },
		"Map with Retry": func(s pipe.Stream[int]) {
			s.Map(same, pipe.RateLimiter(limiter), key, pipe.Retry(3, nil)).Capture(ignore)
		},
		"TryMap": func(s pipe.Stream[int]) {
			ok, failed := pipe.TryMap(s, same, pipe.RateLimiter(limiter), key)
			ok.Capture(ignore)
			failed.Capture(func(context.Context, pipe.Failed[int]) error { t.Error("item is not to blame"); return nil })
		},
		"Capture": func(s pipe.Stream[int]) { s.Capture(ignore, pipe.RateLimiter(limiter), key) },
		"TryCapture": func(s pipe.Stream[int]) {
			pipe.TryCapture(s, ignore, pipe.RateLimiter(limiter), key).
				Capture(func(context.Context, pipe.Failed[int]) error { t.Error("item is not to blame"); return nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			source := &mail{n: 1, endless: true}
			build(pipe.Consume(p, source))
			err := p.Run(context.Background())
			if node := (*glow.NodeError)(nil); !errors.Is(err, errPassword) || !errors.As(err, &node) || node.Node != "call" {
				t.Errorf("got %v", err)
			}
			source.check(t, "release 1 uncounted")
		})
	}
}

// Waiting for the limiter must not keep the run from ending.
func TestRateLimiterStop(t *testing.T) {
	forever := limiterFunc(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	down := limiterFunc(func(context.Context) error { return errors.New("down") })
	for name, limiter := range map[string]pipe.Limiter{"forever": forever, "down": down} {
		synctest.Test(t, func(t *testing.T) {
			p := pipe.New()
			pipe.Read(p, numbers(5)).Map(same, pipe.RateLimiter(limiter), pipe.Replicas(2)).Count()
			time.AfterFunc(time.Minute, func() { _ = p.Stop() })
			begin := time.Now()
			if err := p.Run(context.Background()); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if took := time.Since(begin); took != time.Minute {
				t.Errorf("%s: took %s", name, took)
			}
		})
		// Another branch has enough, so nobody needs the calls
		synctest.Test(t, func(t *testing.T) {
			p := pipe.New()
			items := pipe.Read(p, func(ctx context.Context, emit pipe.Emit[int]) error {
				emit(1)
				<-ctx.Done()
				return nil
			})
			pipe.Merge(items.Map(same, pipe.RateLimiter(limiter)), items.Map(same)).Take(1).Count()
			if err := p.Run(context.Background()); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
}

// An item that can be delivered again must not use up the grace period while the limiter is down.
func TestRateLimiterStopWhenDown(t *testing.T) {
	down := limiterFunc(func(context.Context) error { return errors.New("down") })
	for name, build := range map[string]func(s pipe.Stream[int]){
		"Capture": func(s pipe.Stream[int]) { s.Capture(ignore, pipe.RateLimiter(down)) },
		"Batch": func(s pipe.Stream[int]) {
			pipe.Batch(s, 2, time.Millisecond).Capture(ignore, pipe.RateLimiter(down))
		},
		"Through": func(s pipe.Stream[int]) {
			ok, bad := pipe.Through(s, memqueue.New(), pipe.JSON[int](), pipe.RateLimiter(down))
			ok.Capture(ignore)
			bad.Capture(ignore)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := withGrace()
				source := &mail{n: 2, endless: true}
				build(pipe.Consume(p, source))
				time.AfterFunc(time.Second, func() { _ = p.Stop() })
				begin := time.Now()
				if err := p.Run(context.Background()); err != nil {
					t.Error(err)
				}
				if took := time.Since(begin); took != time.Second {
					t.Errorf("took %s, want 1s", took)
				}
				source.check(t, "release 1 uncounted", "release 2 uncounted")
			})
		})
	}
}

func TestRateLimiterErrors(t *testing.T) {
	limiter := limiterFunc(func(context.Context) error { return nil })
	for name, build := range map[string]func(s pipe.Stream[int]){
		"no limiter": func(s pipe.Stream[int]) { s.Map(same, pipe.RateLimiter(nil)).Count() },
		"other step": func(s pipe.Stream[int]) { s.Filter(isEven, pipe.RateLimiter(limiter)).Count() },
	} {
		p := pipe.New()
		build(pipe.Read(p, numbers(1)))
		if err := p.Run(context.Background()); !errors.Is(err, pipe.ErrBadOption) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// Several limiters are all asked, and each of them for every call.
func TestRateLimiterSeveral(t *testing.T) {
	var asked []string
	limiter := func(name string) pipe.StepOpt {
		return pipe.RateLimiter(limiterFunc(func(context.Context) error { asked = append(asked, name); return nil }))
	}
	p := pipe.New()
	pipe.Read(p, numbers(2)).Map(same, limiter("a"), limiter("b"), pipe.Rate(1, time.Millisecond)).Count()
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"a", "b", "a", "b"}) {
		t.Errorf("got %v", asked)
	}
}
