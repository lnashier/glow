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
)

const ms = time.Millisecond

// clock records when a function is called.
type clock struct {
	mu    sync.Mutex
	begin time.Time
	calls []time.Duration
}

func newClock() *clock {
	return &clock{begin: time.Now()}
}

func (c *clock) call() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, time.Since(c.begin))
}

// check verifies that there are no more than n calls in any period.
func (c *clock) check(t *testing.T, total, n int, per time.Duration) {
	t.Helper()
	if len(c.calls) != total {
		t.Errorf("%d calls, want %d", len(c.calls), total)
	}
	slices.Sort(c.calls)
	for i := n; i < len(c.calls); i++ {
		if d := c.calls[i] - c.calls[i-n]; d < per {
			t.Errorf("%d calls in %s, want at most %d in %s", n+1, d, n, per)
		}
	}
}

func TestRate(t *testing.T) {
	for _, replicas := range []int{1, 8} {
		synctest.Test(t, func(t *testing.T) {
			c := newClock()
			p := pipe.New()
			count := pipe.Read(p, numbers(10)).Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
				c.call()
				time.Sleep(10 * ms)
				emit(n)
				return nil
			}, pipe.Rate(3, 100*ms), pipe.Replicas(replicas)).Count()
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if count.Value() != 10 {
				t.Errorf("counted %d, want 10", count.Value())
			}
			c.check(t, 10, 3, 100*ms)
			// it doesn't wait for longer than needed
			if last := c.calls[9]; last != 300*ms {
				t.Errorf("last call at %s, want 300ms", last)
			}

			// limit is kept for the next run
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			c.check(t, 20, 3, 100*ms)
		})
	}
}

func TestRateEven(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClock()
		p := pipe.New()
		pipe.Read(p, numbers(4)).Capture(func(context.Context, int) error {
			c.call()
			return nil
		}, pipe.Rate(1, 20*ms))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if want := []time.Duration{0, 20 * ms, 40 * ms, 60 * ms}; !slices.Equal(c.calls, want) {
			t.Errorf("called at %v, want %v", c.calls, want)
		}
	})
}

func TestRateCountsRetries(t *testing.T) {
	fail := func(c *clock) func(context.Context, int) error {
		return func(context.Context, int) error {
			c.call()
			return errors.New("busy")
		}
	}
	for name, build := range map[string]func(pipe.Stream[int], *clock, ...pipe.StepOpt) *pipe.Result[int]{
		"capture": func(s pipe.Stream[int], c *clock, opt ...pipe.StepOpt) *pipe.Result[int] {
			return pipe.TryCapture(s, fail(c), opt...).Count()
		},
		"map": func(s pipe.Stream[int], c *clock, opt ...pipe.StepOpt) *pipe.Result[int] {
			ok, failed := pipe.TryMap(s, func(ctx context.Context, n int, _ pipe.Emit[int]) error { return fail(c)(ctx, n) }, opt...)
			ok.Count()
			return failed.Count()
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newClock()
				p := pipe.New()
				failed := build(pipe.Read(p, numbers(5)), c, pipe.Retry(2, nil), pipe.Rate(4, time.Second), pipe.Replicas(3))
				if err := p.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				if failed.Value() != 5 {
					t.Errorf("%d failed, want 5", failed.Value())
				}
				c.check(t, 15, 4, time.Second)
			})
		})
	}
}

func TestRateShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClock()
		p := pipe.New()
		limit := pipe.Rate(5, time.Second)
		nums := pipe.Read(p, numbers(10))
		for range 2 {
			nums.Capture(func(context.Context, int) error {
				c.call()
				return nil
			}, limit)
		}
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		c.check(t, 20, 5, time.Second)
	})
}

// Two limits for the same step are common for APIs, for example per second and per minute.
func TestRateTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newClock()
		p := pipe.New()
		pipe.Read(p, numbers(20)).Capture(func(context.Context, int) error {
			c.call()
			return nil
		}, pipe.Rate(2, time.Second), pipe.Rate(6, time.Minute), pipe.Replicas(5))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		c.check(t, 20, 2, time.Second)
		c.check(t, 20, 6, time.Minute)
	})
}

// Data waiting for its turn is finished within the grace period, and dropped without it.
func TestRateStop(t *testing.T) {
	for _, grace := range []time.Duration{0, time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			c := newClock()
			p := pipe.New(glow.StopGracetime(grace))
			read := 0
			failed := pipe.TryCapture(pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
				for read++; emit(read); read++ {
				}
				return nil
			}), func(context.Context, int) error {
				c.call()
				return nil
			}, pipe.Rate(1, time.Minute), pipe.Replicas(3)).Count()
			done := make(chan error, 1)
			go func() { done <- p.Run(context.Background()) }()
			time.Sleep(90 * time.Second)
			if err := p.Stop(); err != nil {
				t.Error(err)
			}
			if err := <-done; err != nil {
				t.Error(err)
			}
			want := 2
			if grace > 0 {
				want = read
			}
			if len(c.calls) != want || failed.Value() != 0 {
				t.Errorf("called %d times, want %d, failed %d", len(c.calls), want, failed.Value())
			}
		})
	}
}

// Steps waiting for each other must not stop the simulated time, so that pipelines can be tested with synctest.
func TestSimulatedTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		count := pipe.Read(p, numbers(9)).
			Filter(func(int) bool { return true }, pipe.Replicas(3)).
			Peek(func(int) { time.Sleep(time.Second) }).
			Count()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if count.Value() != 9 || p.Uptime() != 9*time.Second {
			t.Errorf("counted %d in %s, want 9 in 9s", count.Value(), p.Uptime())
		}
	})
}

func TestRateErrors(t *testing.T) {
	rate := pipe.Rate(1, time.Second)
	for name, build := range map[string]func(*pipe.Pipeline){
		"read":     func(p *pipe.Pipeline) { pipe.Read(p, numbers(1), rate).Count() },
		"filter":   func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Filter(isEven, rate).Count() },
		"batch":    func(p *pipe.Pipeline) { pipe.Batch(pipe.Read(p, numbers(1)), 1, 0, rate).Count() },
		"number":   func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Map(toText, pipe.Rate(0, time.Second)).Count() },
		"duration": func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Map(toText, pipe.Rate(1, 0)).Count() },
	} {
		p := pipe.New()
		build(p)
		if err := run(t, p); !errors.Is(err, pipe.ErrBadOption) {
			t.Errorf("%s: %v, want %v", name, err, pipe.ErrBadOption)
		}
	}
}
