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

// Emitting after the function has returned is a mistake, but it should not crash the process.
func TestLateEmit(t *testing.T) {
	var late sync.WaitGroup
	emitLater := func(emit func(any)) {
		for i := range 3 {
			late.Go(func() {
				time.Sleep(time.Duration(i) * time.Millisecond)
				emit("late")
			})
		}
	}
	for name, mid := range map[string]glow.NodeOpt{
		"transit": glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
			emitLater(emit)
			return nil
		}),
		"stream": glow.StreamFunc(func(_ context.Context, in <-chan any, emit func(any)) error {
			for range in {
			}
			emitLater(emit)
			return nil
		}),
	} {
		t.Run(name, func(t *testing.T) {
			for range 50 {
				net := glow.New()
				addNode(t, net, "seed", glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
					emit(1)
					emitLater(emit)
					return nil
				}))
				addNode(t, net, "mid", mid)
				addNode(t, net, "last", counter(&atomic.Int64{}))
				addLink(t, net, "seed", "mid")
				addLink(t, net, "mid", "last")
				start(t, net)
			}
			late.Wait()
		})
	}
}

// Data emitted before the function returns is never dropped, no matter which goroutine emits it.
func TestEmitFromGoroutines(t *testing.T) {
	for range 40 {
		net := glow.New()
		var out atomic.Int64
		addNode(t, net, "seed", emitN(1))
		addNode(t, net, "mid", glow.StreamFunc(func(_ context.Context, in <-chan any, emit func(any)) error {
			var wg sync.WaitGroup
			for range in {
				for range 10 {
					wg.Go(func() { emit(1) })
				}
			}
			wg.Wait()
			return nil
		}))
		addNode(t, net, "last", counter(&out))
		addLink(t, net, "seed", "mid")
		addLink(t, net, "mid", "last")
		start(t, net)
		if got := out.Load(); got != 10 {
			t.Fatalf("received %d, want 10", got)
		}
	}
}

func TestStopErrors(t *testing.T) {
	errKilled := errors.New("signal: killed")
	errFull := errors.New("disk is full")
	// killed returns its own error when its context is done, as os/exec does
	killed := glow.BasicFunc(func(ctx context.Context, _ any) (any, error) {
		<-ctx.Done()
		return nil, errKilled
	})
	stop := func(net *glow.Network, _ context.CancelFunc) { _ = net.Stop() }
	cancel := func(_ *glow.Network, cancel context.CancelFunc) { cancel() }

	for name, tc := range map[string]struct {
		opts []glow.NetworkOpt
		last glow.NodeOpt
		end  func(*glow.Network, context.CancelFunc)
		want error
	}{
		"stop":            {last: killed, end: stop},
		"stop on done":    {opts: []glow.NetworkOpt{glow.StopOnDone()}, last: killed, end: cancel},
		"context":         {last: killed, end: cancel, want: context.Canceled},
		"grace runs out":  {opts: []glow.NetworkOpt{glow.StopGracetime(20 * time.Millisecond)}, last: killed, end: stop, want: glow.ErrGraceExceeded},
		"grace on done":   {opts: []glow.NetworkOpt{glow.StopGracetime(20 * time.Millisecond), glow.StopOnDone()}, last: killed, end: cancel, want: glow.ErrGraceExceeded},
		"grace is enough": {opts: []glow.NetworkOpt{glow.StopGracetime(5 * time.Second)}, last: counter(&atomic.Int64{}), end: stop},
		"failure while grace": {opts: []glow.NetworkOpt{glow.StopGracetime(5 * time.Second)}, last: glow.BasicFunc(func(context.Context, any) (any, error) {
			time.Sleep(50 * time.Millisecond)
			return nil, errFull
		}), end: stop, want: errFull},
	} {
		t.Run(name, func(t *testing.T) {
			net := glow.New(tc.opts...)
			var in atomic.Int64
			addNode(t, net, "seed", endless(&in))
			addNode(t, net, "last", tc.last)
			// A buffer lets the seed go on while the last node is stuck
			if err := net.AddLink("seed", "last", glow.Size(10)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := run(ctx, net)
			waitData(t, &in)
			tc.end(net, cancel)
			if err := wait(t, done); !errors.Is(err, tc.want) {
				t.Errorf("Start: %v, want %v", err, tc.want)
			}
		})
	}
}

// A failure that comes before the grace period runs out is reported, even if other nodes take longer than that.
func TestFailureBeforeGraceRunsOut(t *testing.T) {
	errFull := errors.New("disk is full")
	net := glow.New(glow.StopGracetime(50 * time.Millisecond))
	var in atomic.Int64
	addNode(t, net, "seed", endless(&in))
	addNode(t, net, "fails", glow.BasicFunc(func(context.Context, any) (any, error) {
		time.Sleep(20 * time.Millisecond)
		return nil, errFull
	}))
	addNode(t, net, "slow", glow.BasicFunc(func(context.Context, any) (any, error) {
		time.Sleep(150 * time.Millisecond)
		return nil, errors.New("too late")
	}))
	for _, to := range []string{"fails", "slow"} {
		if err := net.AddLink("seed", to, glow.Size(10)); err != nil {
			t.Fatal(err)
		}
	}
	done := run(context.Background(), net)
	waitData(t, &in)
	_ = net.Stop()
	if err := wait(t, done); !errors.Is(err, errFull) {
		t.Errorf("Start: %v, want %v", err, errFull)
	}
}

func TestBadLinkSize(t *testing.T) {
	net := glow.New()
	addNode(t, net, "a", emitN(1))
	addNode(t, net, "b", counter(&atomic.Int64{}))
	if err := net.AddLink("a", "b", glow.Size(-1)); !errors.Is(err, glow.ErrBadLinkSize) {
		t.Errorf("AddLink: %v, want %v", err, glow.ErrBadLinkSize)
	}
	addLink(t, net, "a", "b")
	start(t, net)
}

// A running network can't be changed. Waiting for it to end would hang a node function that tries.
func TestChangeRunningNetwork(t *testing.T) {
	net := glow.New()
	changes := map[string]func() error{
		"AddNode": func() error {
			_, err := net.AddNode(glow.Key("new"), emitN(1))
			return err
		},
		"RemoveNode": func() error { return net.RemoveNode("last") },
		"AddLink":    func() error { return net.AddLink("seed", "other") },
		"RemoveLink": func() error { return net.RemoveLink("seed", "last") },
		"PauseLink":  func() error { return net.PauseLink("seed", "last") },
		"ResumeLink": func() error { return net.ResumeLink("seed", "last") },
		"Purge":      net.Purge,
	}
	check := func(where string) {
		for name, change := range changes {
			if err := change(); !errors.Is(err, glow.ErrNetworkRunning) {
				t.Errorf("%s %s: %v, want %v", name, where, err, glow.ErrNetworkRunning)
			}
		}
	}

	var in atomic.Int64
	addNode(t, net, "seed", endless(&in))
	addNode(t, net, "last", glow.BasicFunc(func(context.Context, any) (any, error) {
		check("in a node function")
		return nil, glow.ErrNodeGoingAway
	}))
	addNode(t, net, "other", counter(&atomic.Int64{}))
	addLink(t, net, "seed", "last")
	addLink(t, net, "other", "last") // so that it is not isolated

	done := run(context.Background(), net)
	waitData(t, &in)
	check("while running")
	_ = net.Stop()
	if err := wait(t, done); err != nil {
		t.Error(err)
	}

	// The network is as it was, and can be changed now
	if nodes, links := len(net.Nodes()), len(net.Links()); nodes != 3 || links != 2 {
		t.Errorf("%d nodes and %d links, want 3 and 2", nodes, links)
	}
	for _, name := range []string{"PauseLink", "ResumeLink", "AddLink", "RemoveLink", "AddNode", "Purge"} {
		if err := changes[name](); err != nil {
			t.Errorf("%s after the run: %v", name, err)
		}
	}
}

// Errors tell which node has failed, no matter what kind of node it is.
func TestErrorNamesNode(t *testing.T) {
	errFull := errors.New("disk is full")
	fails := glow.EmitFunc(func(context.Context, any, func(any)) error { return errFull })
	streamFails := glow.StreamFunc(func(context.Context, <-chan any, func(any)) error { return errFull })
	works := counter(&atomic.Int64{})

	for name, tc := range map[string]struct {
		seed, mid, last glow.NodeOpt
		alone           bool // adds a node without links
		node            string
		want            error
	}{
		"seed":     {seed: fails, mid: works, last: works, node: "seed", want: errFull},
		"transit":  {seed: emitN(1), mid: fails, last: works, node: "mid", want: errFull},
		"stream":   {seed: emitN(1), mid: streamFails, last: works, node: "mid", want: errFull},
		"terminal": {seed: emitN(1), mid: works, last: fails, node: "last", want: errFull},
		"isolated": {seed: emitN(1), mid: works, last: works, alone: true, node: "alone", want: glow.ErrIsolatedNodeFound},
	} {
		t.Run(name, func(t *testing.T) {
			net := glow.New()
			addNode(t, net, "seed", tc.seed)
			addNode(t, net, "mid", tc.mid)
			addNode(t, net, "last", tc.last)
			addLink(t, net, "seed", "mid")
			addLink(t, net, "mid", "last")
			if tc.alone {
				addNode(t, net, "alone", works)
			}
			err := wait(t, run(context.Background(), net))
			if !errors.Is(err, tc.want) {
				t.Fatalf("Start: %v, want %v", err, tc.want)
			}
			var failed *glow.NodeError
			if !errors.As(err, &failed) || failed.Node != tc.node {
				t.Errorf("Start: %#v, want an error of node %s", err, tc.node)
			}
			if got, want := err.Error(), tc.node+": "+tc.want.Error(); got != want {
				t.Errorf("Start: %q, want %q", got, want)
			}
		})
	}
}
