package pipe_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// statsOf returns stats of the step, and checks that the time of every step adds up.
func statsOf(t *testing.T, p *pipe.Pipeline, key string, took time.Duration) pipe.StepStats {
	t.Helper()
	var found *pipe.StepStats
	for _, s := range p.Stats() {
		if got, want := s.Idle+s.Busy+s.Waiting+s.Blocked, took*time.Duration(s.Replicas); got != want {
			t.Errorf("%s: times add up to %s, want %s: %+v", s.Step, got, want, s)
		}
		if s.Step == key {
			found = &s
		}
	}
	if found == nil {
		t.Fatalf("no stats of %s in %+v", key, p.Stats())
	}
	return *found
}

func checkStats(t *testing.T, got, want pipe.StepStats) {
	t.Helper()
	if got != want {
		t.Errorf("\n got %+v\nwant %+v", got, want)
	}
}

// slow is a function of Map that takes some time for each data point.
func slow(d time.Duration) func(context.Context, int, pipe.Emit[int]) error {
	return func(_ context.Context, n int, emit pipe.Emit[int]) error {
		time.Sleep(d)
		emit(n)
		return nil
	}
}

func TestStatsSlowStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		pipe.Read(p, numbers(20), pipe.Key("read")).
			Map(slow(10*ms), pipe.Key("before")).
			Map(slow(100*ms), pipe.Key("slow")).
			Map(slow(10*ms), pipe.Key("after")).
			Count(pipe.Key("count"))
		begin := time.Now()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		took := time.Since(begin)

		if s := statsOf(t, p, "read", took); s.In != 0 || s.Out != 20 || s.Blocked < took/2 {
			t.Errorf("read should be blocked: %+v", s)
		}
		if s := statsOf(t, p, "before", took); s.In != 20 || s.Out != 20 || s.Busy != 200*ms || s.Blocked < took/2 {
			t.Errorf("step before the slow one should be blocked: %+v", s)
		}
		checkStats(t, statsOf(t, p, "slow", took), pipe.StepStats{
			Step: "slow", Replicas: 1, In: 20, Out: 20, Busy: 2000 * ms, Idle: took - 2000*ms,
		})
		checkStats(t, statsOf(t, p, "after", took), pipe.StepStats{
			Step: "after", Replicas: 1, In: 20, Out: 20, Busy: 200 * ms, Idle: took - 200*ms,
		})
		checkStats(t, statsOf(t, p, "count", took), pipe.StepStats{
			Step: "count", Replicas: 1, In: 20, Idle: took,
		})
	})
}

func TestStatsReplicas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		pipe.Read(p, numbers(20)).Map(slow(10*ms), pipe.Key("map"), pipe.Replicas(4)).Count()

		// Values are kept between runs
		for run := 1; run <= 2; run++ {
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			took := time.Duration(run) * 50 * ms
			checkStats(t, statsOf(t, p, "map", took), pipe.StepStats{
				Step: "map", Replicas: 4, In: 20 * run, Out: 20 * run, Busy: 4 * took,
			})
			// Time between runs doesn't count
			time.Sleep(time.Second)
		}
	})
}

func TestStatsErrors(t *testing.T) {
	errOdd := errors.New("odd")
	// Odd numbers fail, and it takes 10ms to find out
	call := func(n int) error {
		time.Sleep(10 * ms)
		if n%2 == 1 {
			return errOdd
		}
		return nil
	}
	mapper := func(_ context.Context, n int, emit pipe.Emit[int]) error {
		emit(n)
		emit(n)
		return call(n)
	}
	sink := func(_ context.Context, n int) error { return call(n) }
	retry := pipe.Retry(2, func(int) time.Duration { return 100 * ms })
	key := pipe.Key("step")

	for name, tc := range map[string]struct {
		add  func(pipe.Stream[int])
		want pipe.StepStats
		err  error
	}{
		"TryMap": {
			add: func(s pipe.Stream[int]) {
				ok, failed := pipe.TryMap(s, mapper, retry, key)
				ok.Count()
				failed.Count()
			},
			// 5 numbers with one call, and 5 with three
			want: pipe.StepStats{In: 10, Out: 10, Retries: 10, Failed: 5, Busy: 200 * ms, Waiting: 1000 * ms},
		},
		"TryCapture": {
			add: func(s pipe.Stream[int]) {
				pipe.TryCapture(s, sink, retry, key).Count()
			},
			want: pipe.StepStats{In: 10, Retries: 10, Failed: 5, Busy: 200 * ms, Waiting: 1000 * ms},
		},
		"Map": {
			add: func(s pipe.Stream[int]) {
				s.Map(mapper, retry, key).Count()
			},
			// 0 is fine, 1 ends the run
			want: pipe.StepStats{In: 2, Out: 2, Retries: 2, Failed: 1, Busy: 40 * ms, Waiting: 200 * ms},
			err:  errOdd,
		},
		"Capture": {
			add: func(s pipe.Stream[int]) {
				s.Capture(sink, key)
			},
			want: pipe.StepStats{In: 2, Failed: 1, Busy: 20 * ms},
			err:  errOdd,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := pipe.New()
				tc.add(pipe.Read(p, numbers(10)))
				begin := time.Now()
				if err := p.Run(context.Background()); !errors.Is(err, tc.err) {
					t.Fatalf("Run: %v, want %v", err, tc.err)
				}
				tc.want.Step, tc.want.Replicas = "step", 1
				checkStats(t, statsOf(t, p, "step", time.Since(begin)), tc.want)
			})
		})
	}
}

func TestStatsRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		pipe.Read(p, numbers(11)).Map(slow(0), pipe.Key("map"), pipe.Rate(1, 100*ms)).Count()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		checkStats(t, statsOf(t, p, "map", 1000*ms), pipe.StepStats{
			Step: "map", Replicas: 1, In: 11, Out: 11, Waiting: 1000 * ms,
		})
	})
}

func TestStatsBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		in := pipe.Read(p, numbers(10))
		pipe.Batch(in, 4, time.Second, pipe.Key("batch")).Capture(func(context.Context, []int) error { return nil })
		pipe.BatchBy(in, func(n int) int {
			time.Sleep(10 * ms)
			return n % 2
		}, 4, time.Second, pipe.Key("by-key")).Count()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if s := statsOf(t, p, "batch", 100*ms); s.In != 10 || s.Out != 3 {
			t.Errorf("batch: %+v", s)
		}
		if s := statsOf(t, p, "by-key", 100*ms); s.In != 10 || s.Out != 4 || s.Busy != 100*ms {
			t.Errorf("by-key: %+v", s)
		}
	})
}

// A call that hangs should be visible while it hangs.
func TestStatsInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		pipe.Read(p, numbers(3), pipe.Key("read")).Capture(func(ctx context.Context, _ int) error {
			<-ctx.Done()
			return nil
		}, pipe.Key("hangs"))
		if got := p.Stats(); len(got) != 2 || got[1] != (pipe.StepStats{Step: "hangs", Replicas: 1}) {
			t.Errorf("before the run: %+v", got)
		}

		done := make(chan error)
		go func() { done <- p.Run(context.Background()) }()
		for i := 1; i <= 3; i++ {
			time.Sleep(time.Minute)
			synctest.Wait()
			took := time.Duration(i) * time.Minute
			checkStats(t, statsOf(t, p, "hangs", took), pipe.StepStats{Step: "hangs", Replicas: 1, In: 1, Busy: took})
			if s := statsOf(t, p, "read", took); s.Blocked != took {
				t.Errorf("read: %+v", s)
			}
		}
		_ = p.Stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// Emit can be called from more than one goroutine, time should not be counted twice.
func TestStatsConcurrentEmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		pipe.Read(p, numbers(5)).Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() { emit(n) })
			}
			wg.Wait()
			return nil
		}, pipe.Key("map")).Capture(func(context.Context, int) error {
			time.Sleep(10 * ms)
			return nil
		})
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if s := statsOf(t, p, "map", 200*ms); s.In != 5 || s.Out != 20 || s.Busy != 0 || s.Blocked < 100*ms {
			t.Errorf("map: %+v", s)
		}
	})
}

// Only steps are reported, in the order they were added. The numbers can be read while running, and turned to JSON.
func TestStatsWhileRunning(t *testing.T) {
	p := pipe.New(glow.StopGracetime(5 * time.Second))
	in := pipe.Read(p, func(ctx context.Context, emit pipe.Emit[int]) error {
		for n := 0; emit(n); n++ {
		}
		return nil
	}, pipe.Key("a"))
	ok, failed := pipe.TryMap(in, slow(0), pipe.Key("b"), pipe.Replicas(3))
	ok.Count(pipe.Key("c"))
	failed.Count(pipe.Key("d"))
	in.Map(slow(0), pipe.Key("e"), pipe.Replicas(2)).Count(pipe.Key("f"))

	done := make(chan error, 1)
	go func() { done <- p.Run(context.Background()) }()
	last := p.Stats()
	for deadline := time.Now().Add(100 * ms); time.Now().Before(deadline); {
		stats := p.Stats()
		if _, err := json.Marshal(stats); err != nil {
			t.Fatal(err)
		}
		keys := ""
		for i, s := range stats {
			keys += s.Step
			if l := last[i]; s.In < l.In || s.Out < l.Out || s.Busy < l.Busy || s.Idle < l.Idle || s.Blocked < l.Blocked {
				t.Fatalf("values went down:\n%+v\n%+v", l, s)
			}
		}
		if keys != "abcdef" {
			t.Fatalf("steps %s, want abcdef", keys)
		}
		last = stats
	}
	_ = p.Stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s := p.Stats()
	if s[0].Out != s[1].In || s[1].Out != s[2].In || s[0].Out != s[4].In || s[4].Out != s[5].In || s[5].In == 0 {
		t.Errorf("data was lost: %+v", s)
	}
}
