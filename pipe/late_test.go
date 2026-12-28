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

func lateOf(t *testing.T, p *pipe.Pipeline, key string) int {
	t.Helper()
	for _, s := range p.Stats() {
		if s.Step == key {
			return s.Late
		}
	}
	t.Fatalf("no stats of %s", key)
	return 0
}

// leaveBehind emits n in time, and -n from a goroutine after the function has returned.
func leaveBehind(t *testing.T, wg *sync.WaitGroup) func(context.Context, int, pipe.Emit[int]) error {
	return func(_ context.Context, n int, emit pipe.Emit[int]) error {
		wg.Go(func() {
			time.Sleep(15 * ms)
			if emit(-n) {
				t.Errorf("late emit of %d returned true", -n)
			}
		})
		emit(n)
		return nil
	}
}

func TestLateEmits(t *testing.T) {
	for name, add := range map[string]func(pipe.Stream[int], func(context.Context, int, pipe.Emit[int]) error) pipe.Stream[int]{
		"Map": func(s pipe.Stream[int], f func(context.Context, int, pipe.Emit[int]) error) pipe.Stream[int] {
			return s.Map(f, pipe.Key("late"))
		},
		"Map with Retry": func(s pipe.Stream[int], f func(context.Context, int, pipe.Emit[int]) error) pipe.Stream[int] {
			return s.Map(f, pipe.Key("late"), pipe.Retry(1, nil))
		},
		"TryMap": func(s pipe.Stream[int], f func(context.Context, int, pipe.Emit[int]) error) pipe.Stream[int] {
			ok, failed := pipe.TryMap(s, f, pipe.Key("late"))
			failed.Count()
			return ok
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var wg sync.WaitGroup
				p := pipe.New()
				// Some items are late while the step waits, some while it works on another item, and some after the run
				got := add(pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
					for n := 1; n <= 5; n++ {
						emit(n)
						time.Sleep(10 * ms)
					}
					return nil
				}), leaveBehind(t, &wg)).Collect()
				if err := p.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				wg.Wait()
				if want := []int{1, 2, 3, 4, 5}; !slices.Equal(got.Value(), want) {
					t.Errorf("got %v, want %v", got.Value(), want)
				}
				if late := lateOf(t, p, "late"); late != 5 {
					t.Errorf("got %d late items, want 5", late)
				}
			})
		})
	}
}

func TestLateEmitOfRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		p := pipe.New()
		got := pipe.Read(p, func(ctx context.Context, emit pipe.Emit[int]) error {
			return leaveBehind(t, &wg)(ctx, 1, emit)
		}, pipe.Key("read")).Collect()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if !slices.Equal(got.Value(), []int{1}) {
			t.Errorf("got %v", got.Value())
		}
		if late := lateOf(t, p, "read"); late != 1 {
			t.Errorf("got %d late items, want 1", late)
		}
	})
}

// What an earlier attempt emits must not end up in the result of a later one.
func TestLateEmitOfEarlierAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		attempt := 0
		p := pipe.New()
		got := pipe.Read(p, numbers(1)).Map(func(_ context.Context, _ int, emit pipe.Emit[int]) error {
			attempt++
			n := attempt
			if n < 3 {
				wg.Go(func() {
					time.Sleep(15 * ms)
					emit(n)
				})
				return errors.New("timeout")
			}
			time.Sleep(100 * ms)
			emit(n)
			return nil
		}, pipe.Key("map"), pipe.Retry(2, func(int) time.Duration { return 10 * ms })).Collect()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if !slices.Equal(got.Value(), []int{3}) {
			t.Errorf("got %v, want only the result of the last attempt", got.Value())
		}
		if late := lateOf(t, p, "map"); late != 2 {
			t.Errorf("got %d late items, want 2", late)
		}
	})
}

// An emit that began before the function returned is in time, even if the next step takes the item only later.
func TestEmitInProgressIsNotLate(t *testing.T) {
	for _, end := range []error{nil, glow.ErrNodeGoingAway} {
		synctest.Test(t, func(t *testing.T) {
			p := pipe.New()
			got := pipe.Read(p, numbers(1)).Map(func(_ context.Context, _ int, emit pipe.Emit[int]) error {
				emit(1)
				for n := 2; n <= 4; n++ {
					go emit(n)
				}
				time.Sleep(ms)
				return end
			}, pipe.Key("map")).Map(slow(10*ms), pipe.Key("slow")).Collect()
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			all := slices.Sorted(slices.Values(got.Value()))
			if !slices.Equal(all, []int{1, 2, 3, 4}) {
				t.Errorf("got %v, want 1 to 4", all)
			}
			if late := lateOf(t, p, "map"); late != 0 {
				t.Errorf("got %d late items, want 0", late)
			}
		})
	}
}

// Data dropped because the run ends or nobody needs it is not a mistake of the function.
func TestLateEmitsAtTheEnd(t *testing.T) {
	// It returns when it is told to, and its goroutine notices that later
	read := func(wg *sync.WaitGroup) func(context.Context, pipe.Emit[int]) error {
		return func(ctx context.Context, emit pipe.Emit[int]) error {
			wg.Go(func() {
				for emit(1) {
					time.Sleep(10 * ms)
				}
			})
			<-ctx.Done()
			return nil
		}
	}
	for name, tc := range map[string]struct {
		opt  []glow.NetworkOpt
		take int
	}{
		"stop":              {take: 1000},
		"stop, with grace":  {take: 1000, opt: []glow.NetworkOpt{glow.StopGracetime(time.Second)}},
		"enough, with Take": {take: 3},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var wg sync.WaitGroup
				p := pipe.New(tc.opt...)
				pipe.Read(p, read(&wg), pipe.Key("read")).Take(tc.take).Count()
				time.AfterFunc(95*ms, func() { _ = p.Stop() })
				if err := p.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				wg.Wait()
				if late := lateOf(t, p, "read"); late != 0 {
					t.Errorf("got %d late items, want 0", late)
				}
			})
		})
	}
}

// A function may emit from several goroutines, also when its items are kept until it succeeds.
func TestTryMapConcurrentEmits(t *testing.T) {
	const items, emits = 50, 100
	p := pipe.New()
	ok, failed := pipe.TryMap(pipe.Read(p, numbers(items)), func(_ context.Context, n int, emit pipe.Emit[int]) error {
		var wg sync.WaitGroup
		for range emits {
			wg.Go(func() { emit(n) })
		}
		wg.Wait()
		return nil
	})
	total := ok.Count()
	failed.Count()
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if total.Value() != items*emits {
		t.Errorf("got %d items, want %d", total.Value(), items*emits)
	}
}
