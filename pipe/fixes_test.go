package pipe_test

import (
	"context"
	"errors"
	"math"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

func TestMergeSameStream(t *testing.T) {
	p := pipe.New()
	in := pipe.Read(p, numbers(3))
	other := in.Filter(func(n int) bool { return n == 0 })
	all := pipe.Merge(in, in, other, in).Collect()
	for range 2 {
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := slices.Sorted(slices.Values(all.Value()))
		if want := []int{0, 0, 0, 0, 1, 1, 1, 2, 2, 2}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}

// NaN is not equal to itself, so it can be added to a map but not deleted.
func TestBatchByNaN(t *testing.T) {
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	const items = 50000
	before := heap()
	var grown uint64
	p := pipe.New()
	in := pipe.Read(p, func(_ context.Context, emit pipe.Emit[float64]) error {
		for range items {
			emit(math.NaN())
		}
		// Batches are still being filled here
		if now := heap(); now > before {
			grown = now - before
		}
		return nil
	})
	count := pipe.BatchBy(in, func(f float64) float64 { return f }, 10, 0, pipe.MaxOpen(5)).Count()
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count.Value() != items {
		t.Errorf("%d batches, want %d", count.Value(), items)
	}
	if grown > 1<<20 {
		t.Errorf("%d KB of memory used", grown/1024)
	}
}

func TestRunGraceExceeded(t *testing.T) {
	p := pipe.New(glow.StopGracetime(20 * time.Millisecond))
	started := make(chan struct{}, 1)
	pipe.Read(p, numbers(10)).Capture(func(ctx context.Context, _ int) error {
		started <- struct{}{}
		<-ctx.Done()
		return nil
	})
	go func() {
		<-started
		_ = p.Stop()
	}()
	if err := p.Run(context.Background()); !errors.Is(err, glow.ErrGraceExceeded) {
		t.Errorf("Run: %v, want %v", err, glow.ErrGraceExceeded)
	}
}

// The key is in the error only once, even though the network adds it.
func TestErrorNamesStep(t *testing.T) {
	errFull := errors.New("disk is full")
	p := pipe.New()
	pipe.Read(p, numbers(3)).Capture(func(context.Context, int) error { return errFull }, pipe.Key("store"), pipe.Retry(1, nil))
	err := p.Run(context.Background())
	var failed *glow.NodeError
	if !errors.As(err, &failed) || failed.Node != "store" || !errors.Is(err, errFull) {
		t.Errorf("Run: %#v, want an error of store", err)
	}
	if got, want := err.Error(), "store: after 2 attempts: disk is full"; got != want {
		t.Errorf("Run: %q, want %q", got, want)
	}
}
