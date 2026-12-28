package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

func checkBatches[T comparable](t *testing.T, got, want [][]T) {
	t.Helper()
	if !slices.EqualFunc(got, want, slices.Equal[[]T]) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestBatchBySize(t *testing.T) {
	for _, tt := range []struct {
		items, size int
		want        [][]int
	}{
		{items: 0, size: 3},
		{items: 2, size: 3, want: [][]int{{0, 1}}},
		{items: 3, size: 3, want: [][]int{{0, 1, 2}}},
		{items: 7, size: 3, want: [][]int{{0, 1, 2}, {3, 4, 5}, {6}}},
		{items: 3, size: 1, want: [][]int{{0}, {1}, {2}}},
	} {
		p := pipe.New()
		got := pipe.Batch(pipe.Read(p, numbers(tt.items)), tt.size, 0).Collect()
		for range 2 {
			mustRun(t, p)
			checkBatches(t, got.Value(), tt.want)
		}
	}
}

func TestBatchByTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		p := pipe.New()
		numbers := pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
			for i, pause := range []time.Duration{
				0, 400 * time.Millisecond, 400 * time.Millisecond, // together
				400 * time.Millisecond,      // too late for the first batch
				3 * time.Second, 0, 0, 0, 0, // full, and one more
			} {
				time.Sleep(pause)
				emit(i)
			}
			time.Sleep(5 * time.Second)
			emit(9)
			return nil
		})
		var got [][]int
		var at []time.Duration
		pipe.Batch(numbers, 4, time.Second).Capture(func(_ context.Context, b []int) error {
			got = append(got, b)
			at = append(at, time.Since(begin))
			return nil
		})
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		checkBatches(t, got, [][]int{{0, 1, 2}, {3}, {4, 5, 6, 7}, {8}, {9}})
		// the last batch doesn't wait, as there is no more input
		want := []time.Duration{1000 * time.Millisecond, 2200 * time.Millisecond, 4200 * time.Millisecond, 5200 * time.Millisecond, 9200 * time.Millisecond}
		if !slices.Equal(at, want) {
			t.Errorf("sent at %v, want %v", at, want)
		}
	})
}

// Batches must not grow, or lose data, while the next step is busy.
func TestBatchSlowNextStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		var got []int
		pipe.Batch(pipe.Read(p, numbers(50)), 4, time.Millisecond).Capture(func(_ context.Context, b []int) error {
			if len(b) == 0 || len(b) > 4 {
				t.Errorf("batch of %d", len(b))
			}
			time.Sleep(time.Second)
			got = append(got, b...)
			return nil
		})
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		checkOnce(t, "batches", got, 50)
		if !slices.IsSorted(got) {
			t.Errorf("out of order: %v", got)
		}
	})
}

func TestBatchReplicas(t *testing.T) {
	p := pipe.New()
	nums := pipe.Read(p, numbers(100))
	batches := pipe.Batch(nums, 7, 0, pipe.Replicas(3)).
		Map(func(_ context.Context, b []int, emit pipe.Emit[int]) error {
			for _, n := range b {
				emit(n)
			}
			return nil
		}, pipe.Replicas(2)).
		Collect()
	all := nums.Count()
	mustRun(t, p)
	checkOnce(t, "batches", batches.Value(), 100)
	if all.Value() != 100 {
		t.Errorf("counted %d, want 100", all.Value())
	}
}

func TestBatchOfInterfaces(t *testing.T) {
	p := pipe.New()
	got := pipe.Batch(pipe.Read(p, func(_ context.Context, emit pipe.Emit[fmt.Stringer]) error {
		emit(nil)
		emit(time.Second)
		return nil
	}), 5, 0).Collect()
	mustRun(t, p)
	checkBatches(t, got.Value(), [][]fmt.Stringer{{nil, time.Second}})
}

func TestBatchRetry(t *testing.T) {
	errBusy := errors.New("busy")
	p := pipe.New()
	failed := pipe.TryCapture(pipe.Batch(pipe.Read(p, numbers(6)), 2, 0), func(_ context.Context, b []int) error {
		if slices.Contains(b, 3) {
			return errBusy
		}
		return nil
	}, pipe.Retry(2, nil)).Collect()
	mustRun(t, p)
	if len(failed.Value()) != 1 {
		t.Fatalf("failed %v, want one batch", failed.Value())
	}
	f := failed.Value()[0]
	if !slices.Equal(f.Item, []int{2, 3}) || f.Attempts != 3 || !errors.Is(f.Err, errBusy) {
		t.Errorf("failed %+v", f)
	}
}

func TestBatchStop(t *testing.T) {
	for _, grace := range []time.Duration{0, 5 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			p := pipe.New(glow.StopGracetime(grace))
			got := pipe.Batch(pipe.Read(p, func(ctx context.Context, emit pipe.Emit[int]) error {
				emit(1)
				emit(2)
				<-ctx.Done()
				return nil
			}), 10, time.Hour).Collect()
			done := make(chan error, 1)
			go func() { done <- p.Run(context.Background()) }()
			synctest.Wait()
			if err := p.Stop(); err != nil {
				t.Error(err)
			}
			if err := <-done; err != nil {
				t.Error(err)
			}
			var want [][]int
			if grace > 0 {
				want = [][]int{{1, 2}}
			}
			checkBatches(t, got.Value(), want)
		})
	}
}

func TestBatchErrors(t *testing.T) {
	for _, tt := range []struct {
		size int
		wait time.Duration
		opt  []pipe.StepOpt
		want error
	}{
		{size: 0, want: pipe.ErrBadOption},
		{size: 1, wait: -1, want: pipe.ErrBadOption},
		{size: 1, opt: []pipe.StepOpt{pipe.Retry(1, nil)}, want: pipe.ErrBadOption},
	} {
		p := pipe.New()
		pipe.Batch(pipe.Read(p, numbers(1)), tt.size, tt.wait, tt.opt...).Count()
		if err := run(t, p); !errors.Is(err, tt.want) || !strings.Contains(err.Error(), "step2-batch: ") {
			t.Errorf("Run: %v, want %v", err, tt.want)
		}
	}
}

type event struct {
	user string
	n    int
}

func userOf(e event) string { return e.user }

// events emits an event for each user in the list, with a pause before each of them.
func events(pause time.Duration, users ...string) func(context.Context, pipe.Emit[event]) error {
	return func(_ context.Context, emit pipe.Emit[event]) error {
		for i, user := range users {
			time.Sleep(pause)
			emit(event{user, i})
		}
		return nil
	}
}

// brief describes batches as key:numbers.
func brief(batches []pipe.KeyBatch[string, event]) []string {
	var out []string
	for _, b := range batches {
		text := b.Key + ":"
		for _, e := range b.Items {
			if e.user != b.Key {
				text += "!"
			}
			text += fmt.Sprint(e.n)
		}
		out = append(out, text)
	}
	return out
}

func TestBatchBy(t *testing.T) {
	for _, tt := range []struct {
		name  string
		users string
		size  int
		opt   []pipe.StepOpt
		want  []string
	}{
		{name: "empty", size: 2},
		{name: "full, then the oldest first", users: "abacab", size: 3, want: []string{"a:024", "b:15", "c:3"}},
		{name: "same key again", users: "aabaab", size: 2, want: []string{"a:01", "a:34", "b:25"}},
		{name: "one open", users: "aabba", size: 9, opt: []pipe.StepOpt{pipe.MaxOpen(1)}, want: []string{"a:01", "b:23", "a:4"}},
		{name: "oldest makes place", users: "abcabd", size: 9, opt: []pipe.StepOpt{pipe.MaxOpen(3)}, want: []string{"a:03", "b:14", "c:2", "d:5"}},
		{name: "size one", users: "aba", size: 1, opt: []pipe.StepOpt{pipe.MaxOpen(1)}, want: []string{"a:0", "b:1", "a:2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := pipe.New()
			var users []string
			for _, r := range tt.users {
				users = append(users, string(r))
			}
			got := pipe.BatchBy(pipe.Read(p, events(0, users...)), userOf, tt.size, 0, tt.opt...).Collect()
			for range 2 {
				mustRun(t, p)
				if !slices.Equal(brief(got.Value()), tt.want) {
					t.Errorf("got %v, want %v", brief(got.Value()), tt.want)
				}
			}
		})
	}
}

func TestBatchByTimeOfEachKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		p := pipe.New()
		var got []string
		// events at 400ms, 800ms, 1200ms and so on
		pipe.BatchBy(pipe.Read(p, events(400*time.Millisecond, "a", "b", "a", "a", "b", "b", "b")), userOf, 3, time.Second).
			Capture(func(_ context.Context, b pipe.KeyBatch[string, event]) error {
				got = append(got, fmt.Sprintf("%s at %s", brief([]pipe.KeyBatch[string, event]{b})[0], time.Since(begin)))
				return nil
			})
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"a:02 at 1.4s",  // a second after 0
			"b:1 at 1.8s",   // a second after 1
			"a:3 at 2.6s",   // a second after 3
			"b:456 at 2.8s", // full
		}
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestBatchByKeepsAllData(t *testing.T) {
	for _, replicas := range []int{1, 3} {
		p := pipe.New()
		var got []int
		pipe.BatchBy(pipe.Read(p, numbers(1000)), func(n int) int { return n % 37 }, 5, time.Millisecond, pipe.MaxOpen(10), pipe.Replicas(replicas)).
			Capture(func(_ context.Context, b pipe.KeyBatch[int, int]) error {
				if len(b.Items) == 0 || len(b.Items) > 5 || !slices.IsSorted(b.Items) {
					t.Errorf("bad batch %v", b)
				}
				for _, n := range b.Items {
					if n%37 != b.Key {
						t.Errorf("%d is in the batch of %d", n, b.Key)
					}
				}
				got = append(got, b.Items...)
				return nil
			})
		mustRun(t, p)
		checkOnce(t, "batches", got, 1000)
	}
}

func TestBatchByErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		build func(pipe.Stream[int])
		want  error
	}{
		"size":     {func(s pipe.Stream[int]) { pipe.BatchBy(s, isEven, 0, 0).Count() }, pipe.ErrBadOption},
		"wait":     {func(s pipe.Stream[int]) { pipe.BatchBy(s, isEven, 1, -1).Count() }, pipe.ErrBadOption},
		"max open": {func(s pipe.Stream[int]) { pipe.BatchBy(s, isEven, 1, 0, pipe.MaxOpen(0)).Count() }, pipe.ErrBadOption},
		"no key":   {func(s pipe.Stream[int]) { pipe.BatchBy[int, int](s, nil, 1, 0).Count() }, glow.ErrNodeFunctionMissing},
		"batch":    {func(s pipe.Stream[int]) { pipe.Batch(s, 1, 0, pipe.MaxOpen(1)).Count() }, pipe.ErrBadOption},
		"map":      {func(s pipe.Stream[int]) { s.Map(toText, pipe.MaxOpen(1)).Count() }, pipe.ErrBadOption},
	} {
		p := pipe.New()
		tt.build(pipe.Read(p, numbers(1)))
		if err := run(t, p); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", name, err, tt.want)
		}
	}
}
