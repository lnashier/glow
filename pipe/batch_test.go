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
		{size: 0, want: pipe.ErrBadBatch},
		{size: 1, wait: -1, want: pipe.ErrBadBatch},
		{size: 1, opt: []pipe.StepOpt{pipe.Retry(1, nil)}, want: pipe.ErrBadRetry},
	} {
		p := pipe.New()
		pipe.Batch(pipe.Read(p, numbers(1)), tt.size, tt.wait, tt.opt...).Count()
		if err := run(t, p); !errors.Is(err, tt.want) || !strings.Contains(err.Error(), "step2-batch: ") {
			t.Errorf("Run: %v, want %v", err, tt.want)
		}
	}
}
