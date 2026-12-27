package glow_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
)

// sum emits the number of data points when there is no more data.
func sum(calls *atomic.Int64) glow.NodeOpt {
	return glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
		calls.Add(1)
		n := 0
		for range in {
			n++
		}
		if ctx.Err() == nil {
			emit(n)
		}
		return nil
	})
}

func keep(got *[]any) glow.NodeOpt {
	return glow.BasicFunc(func(_ context.Context, in any) (any, error) {
		*got = append(*got, in)
		return nil, nil
	})
}

func TestStreamFunc(t *testing.T) {
	net := glow.New()
	var calls atomic.Int64
	var got []any
	addNode(t, net, "seed1", emitN(30))
	addNode(t, net, "seed2", emitN(20))
	addNode(t, net, "sum", sum(&calls))
	addNode(t, net, "last", keep(&got))
	addLink(t, net, "seed1", "sum")
	addLink(t, net, "seed2", "sum")
	addLink(t, net, "sum", "last")

	for range 2 {
		calls.Store(0)
		got = nil
		start(t, net)
		if calls.Load() != 1 || len(got) != 1 || got[0] != 50 {
			t.Errorf("called %d times, got %v, want 50 once", calls.Load(), got)
		}
	}
	link, err := net.Link("seed1", "sum")
	if err != nil {
		t.Fatal(err)
	}
	if link.Tally() != 60 {
		t.Errorf("Tally() = %d, want 60", link.Tally())
	}
}

func TestStreamFuncLast(t *testing.T) {
	net := glow.New()
	var got atomic.Int64
	addNode(t, net, "seed", emitN(30))
	addNode(t, net, "last", glow.StreamFunc(func(_ context.Context, in <-chan any, emit func(any)) error {
		for range in {
			got.Add(1)
		}
		emit("goes nowhere")
		return nil
	}))
	addLink(t, net, "seed", "last")
	start(t, net)
	checkShares(t, 30, &got)
}

func TestStreamFuncWithoutIngress(t *testing.T) {
	net := glow.New()
	var got []any
	addNode(t, net, "sum", sum(&atomic.Int64{}))
	addNode(t, net, "last", keep(&got))
	addLink(t, net, "sum", "last")
	start(t, net)
	if len(got) != 1 || got[0] != 0 {
		t.Errorf("got %v, want 0", got)
	}
}

// Returning early is the same as going away: nothing hangs, and data already emitted is not lost.
func TestStreamFuncReturnsEarly(t *testing.T) {
	for _, result := range []error{nil, glow.ErrNodeGoingAway} {
		net := glow.New()
		var other atomic.Int64
		var got []any
		addNode(t, net, "seed", emitN(100))
		addNode(t, net, "first", glow.StreamFunc(func(_ context.Context, in <-chan any, emit func(any)) error {
			for range 3 {
				emit(<-in)
			}
			return result
		}))
		addNode(t, net, "other", counter(&other))
		addNode(t, net, "last", keep(&got))
		addLink(t, net, "seed", "first")
		addLink(t, net, "seed", "other")
		addLink(t, net, "first", "last")
		start(t, net)
		checkShares(t, 100, &other)
		if len(got) != 3 {
			t.Errorf("got %v, want 3 data points", got)
		}
	}
}

func TestStreamFuncErrors(t *testing.T) {
	errNode := errors.New("node failed")
	net := glow.New()
	addNode(t, net, "seed", endless(&atomic.Int64{}))
	addNode(t, net, "fails", glow.StreamFunc(func(_ context.Context, in <-chan any, _ func(any)) error {
		<-in
		return errNode
	}))
	addNode(t, net, "last", counter(&atomic.Int64{}))
	addLink(t, net, "seed", "fails")
	addLink(t, net, "fails", "last")
	if err := wait(t, run(context.Background(), net)); !errors.Is(err, errNode) {
		t.Errorf("Start: %v, want %v", err, errNode)
	}

	f := glow.StreamFunc(func(context.Context, <-chan any, func(any)) error { return nil })
	if _, err := net.AddNode(glow.Key("two"), f, emitN(1)); !errors.Is(err, glow.ErrTooManyNodeFunction) {
		t.Errorf("AddNode: %v, want %v", err, glow.ErrTooManyNodeFunction)
	}
}

// A function that only reads data must not hang when the network is stopped, and can tell that data is not complete.
func TestStreamFuncStop(t *testing.T) {
	for _, grace := range []time.Duration{0, 5 * time.Second} {
		net := glow.New(glow.StopGracetime(grace))
		var emitted, received atomic.Int64
		var got []any
		addNode(t, net, "seed", endless(&emitted))
		addNode(t, net, "sum", glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
			for range in {
				received.Add(1)
			}
			if ctx.Err() == nil {
				emit("complete")
			}
			return nil
		}))
		addNode(t, net, "last", keep(&got))
		addLink(t, net, "seed", "sum")
		addLink(t, net, "sum", "last")
		done := run(context.Background(), net)
		waitData(t, &received)
		_ = net.Stop()
		if err := wait(t, done); err != nil {
			t.Error(err)
		}
		if grace == 0 && len(got) != 0 {
			t.Error("data is taken as complete after a sudden stop")
		}
		if grace > 0 && (len(got) != 1 || received.Load() != emitted.Load()) {
			t.Errorf("got %v, received %d of %d", got, received.Load(), emitted.Load())
		}
	}
}

func TestStreamFuncMiddleware(t *testing.T) {
	var calls, emitted atomic.Int64
	net := glow.New(glow.Middleware(func(node string, next glow.NodeFunc) glow.NodeFunc {
		if node != "sum" {
			return next
		}
		return func(ctx context.Context, data any, emit func(any)) error {
			calls.Add(1)
			return next(ctx, data, func(out any) {
				emitted.Add(1)
				emit(out)
			})
		}
	}))
	addNode(t, net, "seed", emitN(10))
	addNode(t, net, "sum", sum(&atomic.Int64{}))
	addNode(t, net, "last", counter(&atomic.Int64{}))
	addLink(t, net, "seed", "sum")
	addLink(t, net, "sum", "last")
	start(t, net)
	if calls.Load() != 1 || emitted.Load() != 1 {
		t.Errorf("called %d times, emitted %d", calls.Load(), emitted.Load())
	}
}

// Input that ends because of a failure or a sudden stop must not be taken as complete.
func TestStreamFuncIncompleteInput(t *testing.T) {
	errSeed := errors.New("seed failed")
	for name, end := range map[string]func(context.Context, *glow.Network) error{
		"failure": func(context.Context, *glow.Network) error { return errSeed },
		"stop": func(ctx context.Context, net *glow.Network) error {
			go func() { _ = net.Stop() }()
			<-ctx.Done()
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			var complete atomic.Int64
			for range 300 {
				net := glow.New()
				addNode(t, net, "seed", glow.EmitFunc(func(ctx context.Context, _ any, emit func(any)) error {
					emit(1)
					return end(ctx, net)
				}))
				addNode(t, net, "mid", glow.BasicFunc(func(_ context.Context, in any) (any, error) { return in, nil }))
				addNode(t, net, "last", glow.StreamFunc(func(ctx context.Context, in <-chan any, _ func(any)) error {
					for range in {
					}
					if ctx.Err() == nil {
						complete.Add(1)
					}
					return nil
				}))
				addLink(t, net, "seed", "mid")
				addLink(t, net, "mid", "last")
				err := wait(t, run(context.Background(), net))
				if name == "failure" && !errors.Is(err, errSeed) || name == "stop" && err != nil {
					t.Fatalf("Start: %v", err)
				}
			}
			if got := complete.Load(); got != 0 {
				t.Errorf("input was taken as complete %d times of 300", got)
			}
		})
	}
}

// Nothing is left in the links after a failure.
func TestRestartAfterFailure(t *testing.T) {
	net := glow.New()
	fail := true
	var got atomic.Int64
	addNode(t, net, "seed", emitN(50))
	addNode(t, net, "last", glow.BasicFunc(func(context.Context, any) (any, error) {
		if fail {
			return nil, errors.New("node failed")
		}
		got.Add(1)
		return nil, nil
	}))
	if err := net.AddLink("seed", "last", glow.Size(20)); err != nil {
		t.Fatal(err)
	}
	if err := wait(t, run(context.Background(), net)); err == nil {
		t.Fatal("want an error")
	}
	fail = false
	start(t, net)
	checkShares(t, 50, &got)
}
