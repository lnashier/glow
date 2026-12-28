package pipe_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// endless emits 0, 1, 2 and so on until it is told to stop.
func endless(_ context.Context, emit pipe.Emit[int]) error {
	for n := 0; emit(n); n++ {
	}
	return nil
}

// runs the pipeline, and fails if it doesn't end soon.
func runSoon(t *testing.T, p *pipe.Pipeline) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.Run(context.Background()) }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline did not end")
		return nil
	}
}

func pass(_ context.Context, n int, emit pipe.Emit[int]) error {
	emit(n)
	return nil
}

func TestTake(t *testing.T) {
	first := []int{0, 1, 2, 3, 4}
	for name, tc := range map[string]struct {
		build func(*pipe.Pipeline) pipe.Stream[int]
		want  []int
	}{
		"endless":     {func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, endless).Take(5) }, first},
		"exact":       {func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, numbers(5)).Take(5) }, first},
		"not enough":  {func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, numbers(3)).Take(5) }, first[:3]},
		"none":        {func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, endless).Take(0) }, nil},
		"twice":       {func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, endless).Take(9).Take(5) }, first},
		"twice, more": {func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, endless).Take(5).Take(9) }, first},
		"many steps": {func(p *pipe.Pipeline) pipe.Stream[int] {
			return pipe.Read(p, endless).Map(pass).Filter(func(int) bool { return true }).Peek(func(int) {}).Map(pass, pipe.Retry(2, nil)).Take(5)
		}, first},
		"batches": {func(p *pipe.Pipeline) pipe.Stream[int] {
			return pipe.Batch(pipe.Read(p, endless), 5, 0).Take(1).Map(func(_ context.Context, b []int, emit pipe.Emit[int]) error {
				for _, n := range b {
					emit(n)
				}
				return nil
			})
		}, first},
		"TryMap": {func(p *pipe.Pipeline) pipe.Stream[int] {
			ok, failed := pipe.TryMap(pipe.Read(p, endless), pass)
			// Failed items are used too, but they don't keep the step going
			failed.Capture(func(context.Context, pipe.Failed[int]) error { return nil })
			return ok.Take(5)
		}, first},
		"both branches": {func(p *pipe.Pipeline) pipe.Stream[int] {
			in := pipe.Read(p, endless)
			in.Take(2).Count()
			return in.Take(5)
		}, first},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			got := tc.build(p).Collect()
			for range 3 { // every run takes the same
				if err := runSoon(t, p); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got.Value(), tc.want) {
					t.Errorf("got %v, want %v", got.Value(), tc.want)
				}
			}
		})
	}
}

func TestTakeReplicas(t *testing.T) {
	p := pipe.New()
	count := pipe.Read(p, endless, pipe.Replicas(3)).Map(pass, pipe.Replicas(4)).Take(50, pipe.Replicas(4)).Count()
	for range 20 {
		if err := runSoon(t, p); err != nil {
			t.Fatal(err)
		}
		if count.Value() != 50 {
			t.Fatalf("took %d, want 50", count.Value())
		}
	}
}

// Other branches still get all the data.
func TestTakeKeepsOtherBranches(t *testing.T) {
	var captured, tried atomic.Int64
	for name, other := range map[string]func(pipe.Stream[int]) func() int{
		"count": func(s pipe.Stream[int]) func() int { return s.Count().Value },
		"capture": func(s pipe.Stream[int]) func() int {
			s.Capture(func(context.Context, int) error { captured.Add(1); return nil })
			return func() int { return int(captured.Load()) }
		},
		// It stores items, so it goes on even if nobody needs the ones that failed
		"TryCapture": func(s pipe.Stream[int]) func() int {
			pipe.TryCapture(s, func(context.Context, int) error { tried.Add(1); return errors.New("failed") }).Take(1).Count()
			return func() int { return int(tried.Load()) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			in := pipe.Read(p, numbers(100)).Map(pass)
			taken := in.Take(3).Count()
			got := other(in)
			if err := runSoon(t, p); err != nil {
				t.Fatal(err)
			}
			if taken.Value() != 3 || got() != 100 {
				t.Errorf("took %d, other branch got %d, want 3 and 100", taken.Value(), got())
			}
		})
	}
}

// Read may be waiting for input, and steps for a retry or a rate limit. None of that is needed anymore.
func TestTakeEndsWaiting(t *testing.T) {
	hour := func(int) time.Duration { return time.Hour }
	fail := func(_ context.Context, n int, emit pipe.Emit[int]) error {
		if n > 0 {
			return errors.New("busy")
		}
		emit(n)
		return nil
	}
	waitForMore := func(ctx context.Context, emit pipe.Emit[int]) error {
		emit(0)
		emit(1)
		<-ctx.Done()
		return ctx.Err() // it is not a failure
	}
	for name, build := range map[string]func(*pipe.Pipeline) pipe.Stream[int]{
		"read": func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, waitForMore) },
		"retry": func(p *pipe.Pipeline) pipe.Stream[int] {
			return pipe.Read(p, waitForMore).Map(fail, pipe.Retry(3, hour), pipe.Replicas(2))
		},
		"rate": func(p *pipe.Pipeline) pipe.Stream[int] {
			return pipe.Read(p, waitForMore).Map(pass, pipe.Rate(1, time.Hour))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := pipe.New()
				slow := build(p).Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
					time.Sleep(time.Second) // the steps before are waiting by now
					emit(n)
					return nil
				})
				count := slow.Take(1).Count()
				begin := time.Now()
				if err := p.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(begin); count.Value() != 1 || took > 3*time.Second {
					t.Errorf("took %d items in %s", count.Value(), took)
				}
			})
		})
	}
}

// An error that comes before there is enough data still ends the run.
func TestTakeError(t *testing.T) {
	errThree := errors.New("three")
	for n, want := range map[int]error{2: nil, 10: errThree} {
		p := pipe.New()
		pipe.Read(p, endless).Map(func(_ context.Context, i int, emit pipe.Emit[int]) error {
			if i == 3 {
				time.Sleep(20 * time.Millisecond)
				return errThree
			}
			emit(i)
			return nil
		}).Take(n).Count()
		if err := runSoon(t, p); !errors.Is(err, want) {
			t.Errorf("Take(%d): %v, want %v", n, err, want)
		}
	}
}

// A buffer lets one branch go on while the other one is stuck for a while.
func TestBuffer(t *testing.T) {
	for _, tc := range []struct{ buffer, read, replicas int }{{0, 1, 1}, {20, 1, 1}, {20, 1, 3}, {20, 4, 1}, {20, 4, 3}} {
		synctest.Test(t, func(t *testing.T) {
			p := pipe.New()
			in := pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
				for n := range 100 {
					if !emit(n) {
						break
					}
				}
				return nil
			}, pipe.Replicas(tc.read))
			var fast atomic.Int64
			in.Capture(func(context.Context, int) error { fast.Add(1); return nil })
			slow := in.Map(slow(time.Hour), pipe.Buffer(tc.buffer), pipe.Replicas(tc.replicas))
			slow.Count()

			done := make(chan error, 1)
			go func() { done <- p.Run(context.Background()) }()
			time.Sleep(time.Minute)
			synctest.Wait()
			// Each node holds up to a few items on its own
			if got := int(fast.Load()); got < tc.buffer || got > tc.buffer+5*(tc.read+tc.replicas) {
				t.Errorf("%+v: fast branch got %d items", tc, got)
			}
			_ = p.Stop()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}

func TestBufferKeepsData(t *testing.T) {
	p := pipe.New(glow.StopGracetime(5 * time.Second))
	got := pipe.Read(p, numbers(100)).Map(pass, pipe.Buffer(10)).Map(pass, pipe.Buffer(1000)).Collect(pipe.Buffer(3))
	if err := runSoon(t, p); err != nil {
		t.Fatal(err)
	}
	if !slices.IsSorted(got.Value()) || len(got.Value()) != 100 {
		t.Errorf("got %v", got.Value())
	}
}

func TestMergeAs(t *testing.T) {
	p := pipe.New()
	in := pipe.Read(p, numbers(2), pipe.Key("in"))
	all := pipe.MergeAs("all", in, in, in.Map(pass, pipe.Key("copy"))).Count(pipe.Key("count"))
	if err := runSoon(t, p); err != nil {
		t.Fatal(err)
	}
	if all.Value() != 6 {
		t.Errorf("got %d, want 6", all.Value())
	}
	if s := p.Stats()[2]; s.Step != "all" || s.In != 6 {
		t.Errorf("stats of the merge: %+v", s)
	}
}

func TestTakeAndBufferErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		build func(*pipe.Pipeline)
		want  error
	}{
		"negative take":   {func(p *pipe.Pipeline) { pipe.Read(p, endless).Take(-1).Count() }, pipe.ErrBadOption},
		"negative buffer": {func(p *pipe.Pipeline) { pipe.Read(p, endless).Count(pipe.Buffer(-1)) }, pipe.ErrBadOption},
		"buffer of read":  {func(p *pipe.Pipeline) { pipe.Read(p, endless, pipe.Buffer(1)).Count() }, pipe.ErrBadOption},
		"empty name":      {func(p *pipe.Pipeline) { pipe.MergeAs("", pipe.Read(p, endless)).Count() }, glow.ErrBadNodeKey},
	} {
		p := pipe.New()
		tc.build(p)
		if err := runSoon(t, p); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}
