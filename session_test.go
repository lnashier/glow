package glow_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
)

// endless returns a seed function that emits data points until its context is done.
func endless(emitted *atomic.Int64) glow.NodeOpt {
	return glow.EmitFunc(func(ctx context.Context, _ any, emit func(any)) error {
		for ctx.Err() == nil {
			emitted.Add(1)
			emit(1)
		}
		return nil
	})
}

// run starts the network in the background.
func run(ctx context.Context, net *glow.Network) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- net.Start(ctx)
	}()
	return done
}

// wait returns the result of the network started with run.
func wait(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("network did not finish in time")
		return nil
	}
}

// waitData waits until the node receives some data.
func waitData(t *testing.T, c *atomic.Int64) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); c.Load() < 5; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no data received")
		}
	}
}

func TestObserveRunningNetwork(t *testing.T) {
	net := glow.New()
	var in, out atomic.Int64
	addNode(t, net, "seed", endless(&in))
	addNode(t, net, "mid", counter(&atomic.Int64{}))
	addNode(t, net, "last", counter(&out))
	addLink(t, net, "seed", "mid")
	addLink(t, net, "mid", "last")

	done := run(context.Background(), net)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				net.Uptime()
				if _, err := glow.DOT(net); err != nil {
					t.Error(err)
				}
				for _, link := range net.Links() {
					link.Tally()
					link.Uptime()
				}
				for _, node := range net.Nodes() {
					node.Uptime()
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	waitData(t, &out)
	wg.Wait()
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := net.Stop(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := wait(t, done); err != nil {
		t.Error(err)
	}
	link, err := net.Link("mid", "last")
	if err != nil {
		t.Fatal(err)
	}
	if got := int64(link.Tally()); got != out.Load() {
		t.Errorf("Tally() = %d, want %d", got, out.Load())
	}
}

func TestModifyConcurrently(t *testing.T) {
	net := glow.New(glow.PreventCycles())
	keys := []string{"a", "b", "c", "d", "e"}
	for _, k := range keys {
		addNode(t, net, k, counter(&atomic.Int64{}))
	}
	var added, cycles atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		for _, x := range keys {
			for _, y := range keys {
				wg.Add(1)
				go func() {
					defer wg.Done()
					switch err := net.AddLink(x, y); {
					case err == nil:
						added.Add(1)
					case errors.Is(err, glow.ErrCyclesNotAllowed):
						cycles.Add(1)
					case !errors.Is(err, glow.ErrLinkAlreadyExists):
						t.Errorf("AddLink(%s, %s): %v", x, y, err)
					}
					_ = net.PauseLink(x, y)
					_ = net.ResumeLink(x, y)
					if _, err := glow.DOT(net); err != nil {
						t.Error(err)
					}
				}()
			}
		}
	}
	wg.Wait()
	// every pair can be linked in one direction only
	if got := added.Load(); got != 10 || len(net.Links()) != 10 {
		t.Errorf("added %d links, network has %d, want 10", got, len(net.Links()))
	}
}

func TestPausedIngress(t *testing.T) {
	net := glow.New()
	var mid, last atomic.Int64
	addNode(t, net, "seed", emitN(10))
	addNode(t, net, "mid", glow.BasicFunc(func(_ context.Context, in any) (any, error) {
		mid.Add(1)
		if in == nil {
			return nil, errors.New("called without data")
		}
		return in, nil
	}))
	addNode(t, net, "last", counter(&last))
	addLink(t, net, "seed", "mid")
	addLink(t, net, "mid", "last")

	if err := net.PauseLink("seed", "mid"); err != nil {
		t.Fatal(err)
	}
	start(t, net)
	if mid.Load() != 0 || last.Load() != 0 {
		t.Errorf("nodes called %d and %d times over a paused link", mid.Load(), last.Load())
	}

	if err := net.ResumeLink("seed", "mid"); err != nil {
		t.Fatal(err)
	}
	start(t, net)
	checkShares(t, 10, &mid)
	checkShares(t, 10, &last)
}

func TestPausedIngressKeepsOtherBranch(t *testing.T) {
	net := glow.New()
	var a, b, last atomic.Int64
	addNode(t, net, "seed", emitN(10))
	addNode(t, net, "a", counter(&a))
	addNode(t, net, "b", counter(&b))
	addNode(t, net, "last", counter(&last))
	addLink(t, net, "seed", "a")
	addLink(t, net, "seed", "b")
	addLink(t, net, "a", "last")
	addLink(t, net, "b", "last")
	if err := net.PauseLink("seed", "a"); err != nil {
		t.Fatal(err)
	}

	start(t, net)
	if got := a.Load(); got != 0 {
		t.Errorf("node called %d times over a paused link", got)
	}
	checkShares(t, 10, &b)
	checkShares(t, 10, &last)
}

func TestIsolatedNode(t *testing.T) {
	net := glow.New()
	addNode(t, net, "a", counter(&atomic.Int64{}))
	addNode(t, net, "b", counter(&atomic.Int64{}))
	addLink(t, net, "a", "b")
	if err := net.RemoveLink("a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := wait(t, run(context.Background(), net)); !errors.Is(err, glow.ErrIsolatedNodeFound) {
		t.Errorf("Start: %v, want %v", err, glow.ErrIsolatedNodeFound)
	}
}

func TestStartContext(t *testing.T) {
	newNet := func(out *atomic.Int64) *glow.Network {
		net := glow.New()
		addNode(t, net, "seed", endless(&atomic.Int64{}))
		addNode(t, net, "last", counter(out))
		addLink(t, net, "seed", "last")
		return net
	}

	t.Run("canceled", func(t *testing.T) {
		var out atomic.Int64
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := run(ctx, newNet(&out))
		waitData(t, &out)
		cancel()
		if err := wait(t, done); !errors.Is(err, context.Canceled) {
			t.Errorf("Start: %v, want %v", err, context.Canceled)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := wait(t, run(ctx, newNet(&atomic.Int64{}))); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Start: %v, want %v", err, context.DeadlineExceeded)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		var out atomic.Int64
		net := newNet(&out)
		done := run(context.Background(), net)
		waitData(t, &out)
		if err := net.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := wait(t, done); err != nil {
			t.Errorf("Start: %v, want nil", err)
		}
	})
}

// Node functions commonly return the context error, it is not a failure when the network is stopped.
func TestStopWithNodeReturningContextError(t *testing.T) {
	for _, grace := range []time.Duration{0, 5 * time.Second} {
		net := glow.New(glow.StopGracetime(grace))
		var out atomic.Int64
		addNode(t, net, "seed", glow.EmitFunc(func(ctx context.Context, _ any, emit func(any)) error {
			for ctx.Err() == nil {
				emit(1)
			}
			return ctx.Err()
		}))
		addNode(t, net, "last", counter(&out))
		addLink(t, net, "seed", "last")
		done := run(context.Background(), net)
		waitData(t, &out)
		if err := net.Stop(); err != nil {
			t.Fatal(err)
		}
		if err := wait(t, done); err != nil {
			t.Errorf("grace=%s: Start: %v, want nil", grace, err)
		}
	}
}

func TestStopBeforeStart(t *testing.T) {
	net := glow.New()
	var in, out atomic.Int64
	addNode(t, net, "seed", endless(&in))
	addNode(t, net, "last", counter(&out))
	addLink(t, net, "seed", "last")

	if err := net.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := wait(t, run(context.Background(), net)); err != nil {
		t.Errorf("Start: %v, want nil", err)
	}
	if got := in.Load(); got != 0 {
		t.Errorf("seed emitted %d data points in a stopped network", got)
	}

	// the request is used up, so the network can be started again
	done := run(context.Background(), net)
	waitData(t, &out)
	_ = net.Stop()
	if err := wait(t, done); err != nil {
		t.Error(err)
	}

	// a late request doesn't affect the next session
	_ = net.Stop()
	out.Store(0)
	done = run(context.Background(), net)
	waitData(t, &out)
	_ = net.Stop()
	if err := wait(t, done); err != nil {
		t.Error(err)
	}
}

func TestStopGracetimeFinishesData(t *testing.T) {
	net := glow.New(glow.StopGracetime(5 * time.Second))
	var emitted, basic, mid, out atomic.Int64
	addNode(t, net, "seed", endless(&emitted))
	addNode(t, net, "basic", glow.BasicFunc(func(ctx context.Context, _ any) (any, error) {
		select {
		case <-ctx.Done():
			// nothing was produced
			return nil, nil
		case <-time.After(time.Millisecond):
			basic.Add(1)
			return 1, nil
		}
	}))
	addNode(t, net, "mid", glow.BasicFunc(func(ctx context.Context, in any) (any, error) {
		if ctx.Err() != nil {
			t.Error("context is done while data is in progress")
		}
		if in == nil {
			t.Error("called without data")
		}
		mid.Add(1)
		return in, nil
	}))
	addNode(t, net, "last", counter(&out))
	addLink(t, net, "seed", "mid")
	addLink(t, net, "basic", "mid")
	if err := net.AddLink("mid", "last", glow.Size(50)); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		done := run(context.Background(), net)
		waitData(t, &out)
		begin := time.Now()
		if err := net.Stop(); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begin); took > 3*time.Second {
			t.Errorf("Stop took %s, it should not wait for the full grace period", took)
		}
		if err := wait(t, done); err != nil {
			t.Error(err)
		}
		in := emitted.Swap(0) + basic.Swap(0)
		if m, o := mid.Swap(0), out.Swap(0); m != in || o != in {
			t.Errorf("emitted %d, mid received %d, last received %d", in, m, o)
		}
	}
}

func TestStopGracetimeDeadline(t *testing.T) {
	const grace = 100 * time.Millisecond
	net := glow.New(glow.StopGracetime(grace))
	var a, b atomic.Int64
	addNode(t, net, "seed", emitN(1))
	addNode(t, net, "a", counter(&a))
	addNode(t, net, "b", counter(&b))
	addLink(t, net, "seed", "a")
	// data goes around the loop forever
	addLink(t, net, "a", "b")
	addLink(t, net, "b", "a")

	done := run(context.Background(), net)
	waitData(t, &b)
	begin := time.Now()
	if err := net.Stop(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took < grace || took > 3*time.Second {
		t.Errorf("Stop took %s, want about %s", took, grace)
	}
	if err := wait(t, done); !errors.Is(err, glow.ErrGraceExceeded) {
		t.Errorf("Start: %v, want %v", err, glow.ErrGraceExceeded)
	}
}

func TestStopGracetimeNodeError(t *testing.T) {
	errNode := errors.New("node failed")
	net := glow.New(glow.StopGracetime(5 * time.Second))
	var stopping atomic.Bool
	var out atomic.Int64
	addNode(t, net, "seed", glow.EmitFunc(func(ctx context.Context, _ any, emit func(any)) error {
		for ctx.Err() == nil {
			emit(1)
		}
		stopping.Store(true)
		emit(1)
		return nil
	}))
	addNode(t, net, "last", glow.BasicFunc(func(context.Context, any) (any, error) {
		out.Add(1)
		if stopping.Load() {
			return nil, errNode
		}
		return nil, nil
	}))
	addLink(t, net, "seed", "last")

	done := run(context.Background(), net)
	waitData(t, &out)
	_ = net.Stop()
	if err := wait(t, done); !errors.Is(err, errNode) {
		t.Errorf("Start: %v, want %v", err, errNode)
	}
}

func TestStopOnDone(t *testing.T) {
	newNet := func(in, out *atomic.Int64, opt ...glow.NetworkOpt) *glow.Network {
		net := glow.New(append(opt, glow.StopOnDone())...)
		addNode(t, net, "seed", endless(in))
		addNode(t, net, "mid", glow.BasicFunc(func(ctx context.Context, data any) (any, error) {
			return data, nil
		}))
		addNode(t, net, "last", counter(out))
		if err := net.AddLink("seed", "mid", glow.Size(50)); err != nil {
			t.Fatal(err)
		}
		addLink(t, net, "mid", "last")
		return net
	}

	t.Run("finishes data", func(t *testing.T) {
		var in, out atomic.Int64
		net := newNet(&in, &out, glow.StopGracetime(5*time.Second))
		for range 2 {
			in.Store(0)
			out.Store(0)
			ctx, cancel := context.WithCancel(context.Background())
			done := run(ctx, net)
			waitData(t, &out)
			cancel()
			if err := wait(t, done); err != nil {
				t.Errorf("Start: %v, want nil", err)
			}
			if in.Load() != out.Load() {
				t.Errorf("emitted %d, received %d", in.Load(), out.Load())
			}
		}
	})
	t.Run("without grace period", func(t *testing.T) {
		var in, out atomic.Int64
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := wait(t, run(ctx, newNet(&in, &out))); err != nil {
			t.Errorf("Start: %v, want nil", err)
		}
	})
	// Unlike Stop, it can't come too early or too late when the network is started again and again
	t.Run("done before start", func(t *testing.T) {
		var in, out atomic.Int64
		net := newNet(&in, &out, glow.StopGracetime(5*time.Second))
		ctx, cancel := context.WithCancel(context.Background())
		done := run(ctx, net)
		waitData(t, &out)
		cancel()
		if err := wait(t, done); err != nil {
			t.Error(err)
		}
		if err := wait(t, run(ctx, net)); err != nil {
			t.Errorf("Start: %v, want nil", err)
		}
	})
	t.Run("node error", func(t *testing.T) {
		errNode := errors.New("node failed")
		net := glow.New(glow.StopOnDone(), glow.StopGracetime(5*time.Second))
		addNode(t, net, "seed", emitN(1))
		addNode(t, net, "last", glow.BasicFunc(func(context.Context, any) (any, error) { return nil, errNode }))
		addLink(t, net, "seed", "last")
		if err := wait(t, run(context.Background(), net)); !errors.Is(err, errNode) {
			t.Errorf("Start: %v, want %v", err, errNode)
		}
	})
}
