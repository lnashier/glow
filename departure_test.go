package glow_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
)

// leaveAfter returns a node function that forwards n data points and then goes away.
func leaveAfter(n int64, c *atomic.Int64) glow.NodeOpt {
	return glow.BasicFunc(func(_ context.Context, in any) (any, error) {
		if c.Load() >= n {
			return nil, glow.ErrNodeGoingAway
		}
		c.Add(1)
		return in, nil
	})
}

func TestTerminalGoingAway(t *testing.T) {
	net := glow.New()
	var gone, stays atomic.Int64
	addNode(t, net, "seed", emitN(50))
	addNode(t, net, "gone", leaveAfter(3, &gone))
	addNode(t, net, "stays", counter(&stays))
	addLink(t, net, "seed", "gone")
	addLink(t, net, "seed", "stays")

	start(t, net)
	checkShares(t, 3, &gone)
	checkShares(t, 50, &stays)

	// node is back in the new session
	start(t, net)
	checkShares(t, 3, &gone)
	checkShares(t, 50, &stays)
}

func TestTransitGoingAway(t *testing.T) {
	net := glow.New()
	var gone, last atomic.Int64
	addNode(t, net, "seed", emitN(50))
	addNode(t, net, "gone", leaveAfter(3, &gone))
	addNode(t, net, "last", counter(&last))
	addLink(t, net, "seed", "gone")
	addLink(t, net, "gone", "last")

	start(t, net)
	checkShares(t, 3, &gone)
	checkShares(t, 3, &last)
}

// Node leaves as a whole, even if it is idle on the other ingress links.
func TestGoingAwayWithManyIngress(t *testing.T) {
	for _, transit := range []bool{false, true} {
		net := glow.New()
		var calls, last atomic.Int64
		left := make(chan struct{})
		addNode(t, net, "seed1", emitN(1))
		addNode(t, net, "seed2", glow.EmitFunc(func(ctx context.Context, _ any, emit func(any)) error {
			select {
			case <-ctx.Done():
			case <-left:
				time.Sleep(20 * time.Millisecond)
			}
			for i := range 50 {
				emit(i)
			}
			return nil
		}))
		addNode(t, net, "gone", glow.BasicFunc(func(context.Context, any) (any, error) {
			if calls.Add(1) == 1 {
				close(left)
			}
			return nil, glow.ErrNodeGoingAway
		}))
		addLink(t, net, "seed1", "gone")
		addLink(t, net, "seed2", "gone")
		if transit {
			addNode(t, net, "last", counter(&last))
			addLink(t, net, "gone", "last")
		}

		start(t, net)
		if got := calls.Load(); got != 1 {
			t.Errorf("transit=%v: node called %d times, want 1", transit, got)
		}
	}
}

// Remaining nodes take over the share of the node that went away.
func TestDistributorGoingAway(t *testing.T) {
	net := glow.New()
	var gone, a, b atomic.Int64
	addNode(t, net, "seed", emitN(60), glow.Distributor())
	addNode(t, net, "gone", glow.BasicFunc(func(context.Context, any) (any, error) {
		gone.Add(1)
		return nil, glow.ErrNodeGoingAway
	}))
	addNode(t, net, "a", counter(&a))
	addNode(t, net, "b", counter(&b))
	addLink(t, net, "seed", "gone")
	addLink(t, net, "seed", "a")
	addLink(t, net, "seed", "b")

	for range 2 {
		start(t, net)
		if got := gone.Load(); got != 1 {
			t.Errorf("node called %d times, want 1", got)
		}
		checkShares(t, 60, &gone, &a, &b)
	}
}

func TestDistributorAllGoingAway(t *testing.T) {
	net := glow.New()
	var a, b atomic.Int64
	addNode(t, net, "seed", emitN(60), glow.Distributor())
	addNode(t, net, "a", leaveAfter(3, &a))
	addNode(t, net, "b", leaveAfter(3, &b))
	addNode(t, net, "paused", counter(&atomic.Int64{}))
	addNode(t, net, "other", emitN(1))
	addLink(t, net, "seed", "a")
	addLink(t, net, "seed", "b")
	// a paused link has no reader to take over
	addLink(t, net, "seed", "paused")
	addLink(t, net, "other", "paused")
	if err := net.PauseLink("seed", "paused"); err != nil {
		t.Fatal(err)
	}

	start(t, net)
	checkShares(t, 6, &a, &b)
}

// A node leaving the loop ends the loop.
func TestLoopGoingAway(t *testing.T) {
	net := glow.New()
	var a, b atomic.Int64
	addNode(t, net, "seed", emitN(1))
	addNode(t, net, "a", leaveAfter(5, &a))
	addNode(t, net, "b", counter(&b))
	addLink(t, net, "seed", "a")
	addLink(t, net, "a", "b")
	addLink(t, net, "b", "a")

	start(t, net)
	checkShares(t, 5, &a)
	checkShares(t, 5, &b)
}

func TestErrorAfterGoingAway(t *testing.T) {
	net := glow.New()
	addNode(t, net, "seed", glow.BasicFunc(func(context.Context, any) (any, error) { return 1, nil }))
	addNode(t, net, "gone", leaveAfter(1, &atomic.Int64{}))
	var n atomic.Int64
	addNode(t, net, "fails", glow.BasicFunc(func(context.Context, any) (any, error) {
		if n.Add(1) > 20 {
			return nil, context.DeadlineExceeded
		}
		return nil, nil
	}))
	addLink(t, net, "seed", "gone")
	addLink(t, net, "seed", "fails")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := net.Start(ctx); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Errorf("Start: %v, want the node error", err)
	}
}
