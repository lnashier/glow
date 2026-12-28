package pipe_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// parted is a pipeline of three parts: read, double and store.
type parted struct {
	*pipe.Pipeline
	mu     sync.Mutex
	stored []int
	result *pipe.Result[int]
}

func newParted(first, second pipe.Queue, items int) *parted {
	p := &parted{Pipeline: pipe.New(glow.StopGracetime(time.Minute))}
	json := pipe.JSON[int]()
	s, bad := pipe.Through(pipe.Read(p.Pipeline, numbers(items), pipe.Part("read")), first, json, pipe.Part("double"), pipe.Key("first"))
	bad.Capture(ignore)
	doubled := s.Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
		emit(2 * n)
		return nil
	}, pipe.Key("double"), pipe.Replicas(2))
	s, bad = pipe.Through(doubled, second, json, pipe.Part("store"), pipe.Key("second"))
	bad.Capture(ignore)
	p.result = s.Count()
	pipe.Batch(s, 7, time.Millisecond).Capture(func(_ context.Context, b []int) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.stored = append(p.stored, b...)
		return nil
	})
	return p
}

func (p *parted) items() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Sorted(slices.Values(p.stored))
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !f(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s doesn't happen", what)
		}
	}
}

// The parts have the same result in one pipeline and spread over several ones, which stand for processes.
func TestRunParts(t *testing.T) {
	const items = 100
	var want []int
	for n := range items {
		want = append(want, 2*n)
	}
	ctx := context.Background()

	t.Run("Run", func(t *testing.T) {
		p := newParted(memqueue.New(), memqueue.New(), items)
		time.AfterFunc(0, func() {
			waitFor(t, "the end", func() bool { return len(p.items()) == items })
			_ = p.Stop()
		})
		if err := p.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if got := p.items(); !slices.Equal(got, want) || p.result.Value() != items {
			t.Errorf("got %v, count %d", got, p.result.Value())
		}
	})

	t.Run("RunParts", func(t *testing.T) {
		first, second := memqueue.New(), memqueue.New()
		var all []*parted
		start := func(names ...string) (*parted, chan error) {
			p := newParted(first, second, items)
			all = append(all, p)
			done := make(chan error, 1)
			go func() { done <- p.RunParts(ctx, names...) }()
			return p, done
		}

		// This one ends by itself, and nobody takes anything out of the queue
		reader, done := start("read")
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if first.Len() != items {
			t.Fatalf("%d items are in the first queue, want %d", first.Len(), items)
		}
		if _, ok := reader.result.Get(); ok {
			t.Error("there is a result of a part that didn't run")
		}
		for _, s := range reader.Stats() {
			if s.In+s.Out > 0 && s.Step != "first" && !strings.HasSuffix(s.Step, "-read") {
				t.Errorf("step of another part has worked: %+v", s)
			}
		}

		// Two of them share the work
		_, double1 := start("double")
		_, double2 := start("double")
		waitFor(t, "doubling", func() bool { return first.Len() == 0 })
		if second.Len() != items {
			t.Errorf("%d items are in the second queue, want %d", second.Len(), items)
		}
		store, stored := start("store")
		waitFor(t, "storing", func() bool { return second.Len() == 0 })
		for _, p := range all {
			_ = p.Stop()
		}
		for _, done := range []chan error{double1, double2, stored} {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		if got := store.items(); !slices.Equal(got, want) || store.result.Value() != items {
			t.Errorf("got %v, count %d", got, store.result.Value())
		}
	})

	t.Run("several parts, and again", func(t *testing.T) {
		first, second := memqueue.New(), memqueue.New()
		p := newParted(first, second, items)
		if err := p.RunParts(ctx, "read"); err != nil {
			t.Fatal(err)
		}
		go func() {
			waitFor(t, "the end", func() bool { return first.Len()+second.Len() == 0 })
			_ = p.Stop()
		}()
		if err := p.RunParts(ctx, "store", "double"); err != nil {
			t.Fatal(err)
		}
		if got := p.items(); !slices.Equal(got, want) {
			t.Errorf("got %v", got)
		}
	})
}

// Streams that are merged later belong to one part.
func TestPartsMerged(t *testing.T) {
	p := pipe.New()
	a := pipe.Read(p, numbers(3), pipe.Part("in"))
	b := pipe.Read(p, numbers(4)).Map(same)
	merged := pipe.Merge(a, b).Count()
	other := pipe.Read(p, numbers(5), pipe.Part("other")).Count()
	if err := p.RunParts(context.Background(), "in"); err != nil {
		t.Fatal(err)
	}
	if merged.Value() != 7 {
		t.Errorf("got %d, want 7", merged.Value())
	}
	if n, ok := other.Get(); ok {
		t.Errorf("got %d from a part that didn't run", n)
	}
}

func TestPartErrors(t *testing.T) {
	good := func(p *pipe.Pipeline) {
		pipe.Read(p, numbers(1), pipe.Part("a")).Count()
		pipe.Read(p, numbers(1), pipe.Part("b")).Count()
	}
	for name, tc := range map[string]struct {
		build func(p *pipe.Pipeline)
		names []string
		run   bool // Run fails too
	}{
		"no name given":     {good, nil, false},
		"unknown name":      {good, []string{"a", "c"}, false},
		"part without name": {func(p *pipe.Pipeline) { good(p); pipe.Read(p, numbers(1)).Count() }, []string{"a"}, false},
		"two names": {func(p *pipe.Pipeline) {
			pipe.Merge(pipe.Read(p, numbers(1), pipe.Part("a")), pipe.Read(p, numbers(1), pipe.Part("b"))).Count()
		}, []string{"a"}, true},
		"empty name": {func(p *pipe.Pipeline) { pipe.Read(p, numbers(1), pipe.Part("")).Count() }, []string{""}, true},
		"other step": {func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Map(same, pipe.Part("a")).Count() }, []string{"a"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			tc.build(p)
			if err := p.RunParts(context.Background(), tc.names...); !errors.Is(err, pipe.ErrBadOption) {
				t.Errorf("RunParts: got %v", err)
			}
			if err := p.Run(context.Background()); errors.Is(err, pipe.ErrBadOption) != tc.run {
				t.Errorf("Run: got %v", err)
			}
		})
	}
}
