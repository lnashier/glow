package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// ids writes down the IDs of the items that get to its functions.
type ids struct {
	mu  sync.Mutex
	got []string
}

func (s *ids) add(ctx context.Context) {
	id, attempt := pipe.DeliveryOf(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, fmt.Sprintf("%s %d", id, attempt))
}

func note[T any](s *ids) func(context.Context, T) error {
	return func(ctx context.Context, _ T) error {
		s.add(ctx)
		return nil
	}
}

func TestDeliveryOf(t *testing.T) {
	twice := func(_ context.Context, n int, emit pipe.Emit[int]) error {
		emit(n)
		emit(n)
		return nil
	}
	split := pipe.Key("split")
	for name, tc := range map[string]struct {
		build func(p *pipe.Pipeline, s pipe.Stream[int], got *ids)
		want  []string // for items 1 and 2, delivered for the third time
	}{
		"source": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int], got *ids) { s.Capture(note[int](got)) },
			want:  []string{"m1 3", "m2 3"},
		},
		"passed on": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int], got *ids) {
				s = s.Filter(func(int) bool { return true }).Peek(func(int) {}).Take(100)
				pipe.Merge(s).Capture(note[int](got), pipe.Replicas(3))
				s.Capture(ignore, pipe.Replicas(2))
			},
			want: []string{"m1 3", "m2 3"},
		},
		"Map": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int], got *ids) {
				s.Map(twice, split, pipe.Replicas(2)).Map(same, pipe.Key("same")).Capture(note[int](got))
			},
			want: []string{"m1/split.0/same.0 3", "m1/split.1/same.0 3", "m2/split.0/same.0 3", "m2/split.1/same.0 3"},
		},
		"Map with Retry": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int], got *ids) {
				calls := 0
				s.Map(func(ctx context.Context, n int, emit pipe.Emit[int]) error {
					if calls++; calls%2 == 1 {
						emit(n) // dropped, so it must not count
						return errors.New("try again")
					}
					return twice(ctx, n, emit)
				}, split, pipe.Retry(1, nil)).Capture(note[int](got))
			},
			want: []string{"m1/split.0 3", "m1/split.1 3", "m2/split.0 3", "m2/split.1 3"},
		},
		"TryMap": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int], got *ids) {
				ok, failed := pipe.TryMap(s, func(ctx context.Context, n int, emit pipe.Emit[int]) error {
					got.add(ctx)
					if n == 2 {
						return errors.New("bad")
					}
					return twice(ctx, n, emit)
				}, split)
				ok.Capture(note[int](got))
				failed.Capture(note[pipe.Failed[int]](got))
			},
			want: []string{"m1 3", "m2 3", "m1/split.0 3", "m1/split.1 3", "m2 3"},
		},
		"TryCapture": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int], got *ids) {
				pipe.TryCapture(s, func(context.Context, int) error { return errors.New("bad") }).
					Capture(note[pipe.Failed[int]](got))
			},
			want: []string{"m1 3", "m2 3"},
		},
		"Batch": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int], got *ids) {
				b := pipe.Batch(s, 2, time.Second)
				b.Capture(note[[]int](got))
				b.Map(func(_ context.Context, _ []int, emit pipe.Emit[int]) error {
					emit(1)
					return nil
				}).Capture(note[int](got))
			},
			want: []string{" 0", " 0"},
		},
		"Read": {
			build: func(p *pipe.Pipeline, s pipe.Stream[int], got *ids) {
				s.Capture(ignore)
				pipe.Read(p, numbers(1)).Capture(note[int](got))
			},
			want: []string{" 0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			got := &ids{}
			tc.build(p, pipe.Consume(p, &mail{n: 2, attempt: 3}), got)
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			slices.Sort(got.got)
			slices.Sort(tc.want)
			if !slices.Equal(got.got, tc.want) {
				t.Errorf("\n got %q\nwant %q", got.got, tc.want)
			}
		})
	}
}

func TestDeliveryOfWithoutID(t *testing.T) {
	p := pipe.New()
	got := &ids{}
	pipe.Consume(p, sourceFunc[int](func(_ context.Context, emit func(pipe.Delivery[int]) bool) error {
		emit(pipe.Delivery[int]{Attempt: 2})
		return nil
	})).Map(same).Capture(note[int](got))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.got, []string{" 2"}) {
		t.Errorf("got %q", got.got)
	}
}

func TestMaxDeliveries(t *testing.T) {
	for _, tc := range []struct {
		attempt, fresh, exhausted int
	}{{1, 2, 0}, {3, 2, 0}, {4, 0, 2}} {
		p := pipe.New()
		source := &mail{n: 2, attempt: tc.attempt}
		got := &ids{}
		fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, source), 3, pipe.Key("max"))
		count := fresh.Count()
		fresh.Capture(note[int](got))
		failed := exhausted.Collect()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		source.check(t, "ack 1", "ack 2")
		if count.Value() != tc.fresh || len(failed.Value()) != tc.exhausted {
			t.Errorf("attempt %d: got %d items and %d exhausted ones", tc.attempt, count.Value(), len(failed.Value()))
		}
		for _, f := range failed.Value() {
			if !errors.Is(f.Err, pipe.ErrMaxDeliveries) || f.Attempts != tc.attempt {
				t.Errorf("got %+v", f)
			}
		}
		// The step only passes items on
		if tc.fresh > 0 && got.got[0] != fmt.Sprintf("m1 %d", tc.attempt) {
			t.Errorf("got %q", got.got)
		}
		if s := p.Stats()[1]; s.In != 2 || s.Out != tc.fresh || s.Failed != tc.exhausted {
			t.Errorf("got %+v", s)
		}
	}
}

func TestMaxDeliveriesErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		n      int
		stream func(p *pipe.Pipeline) pipe.Stream[int]
	}{
		"number is zero":       {0, func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Consume(p, &mail{n: 1, attempt: 1}) }},
		"source doesn't count": {1, func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Consume(p, &mail{n: 1}) }},
		"after Read":           {1, func(p *pipe.Pipeline) pipe.Stream[int] { return pipe.Read(p, numbers(1)) }},
		"made from a batch": {1, func(p *pipe.Pipeline) pipe.Stream[int] {
			return pipe.Batch(pipe.Consume(p, &mail{n: 1, attempt: 1}), 1, time.Second).
				Map(func(context.Context, []int, pipe.Emit[int]) error { return nil })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			fresh, exhausted := pipe.MaxDeliveries(tc.stream(p), tc.n)
			fresh.Capture(ignore)
			exhausted.Capture(ignore)
			if err := p.Run(context.Background()); !errors.Is(err, pipe.ErrBadMaxDeliveries) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestConsumeStatsInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New(glow.StopGracetime(time.Minute))
		// The first item is captured after 10s, and acknowledged 10s later. The second one takes the same time after that.
		source := &mail{n: 2, settling: func(context.Context) error {
			time.Sleep(10 * time.Second)
			return nil
		}}
		pipe.Consume(p, source, pipe.Key("consume")).Capture(func(context.Context, int) error {
			time.Sleep(10 * time.Second)
			return nil
		}, pipe.Buffer(2))
		check := func(inProgress int, oldest time.Duration) {
			t.Helper()
			synctest.Wait()
			all := p.Stats()
			if s := all[0]; s.InProgress != inProgress || s.Oldest != oldest {
				t.Errorf("got %d items, the oldest for %s, want %d and %s", s.InProgress, s.Oldest, inProgress, oldest)
			}
			if s := all[1]; s.InProgress != 0 || s.Oldest != 0 {
				t.Errorf("only Consume should have items in progress: %+v", s)
			}
		}
		check(0, 0)
		done := make(chan error)
		go func() { done <- p.Run(context.Background()) }()
		time.Sleep(5 * time.Second)
		check(2, 5*time.Second)
		time.Sleep(10 * time.Second)
		check(2, 15*time.Second) // the call of Ack is not over
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		check(0, 0)
	})
}
