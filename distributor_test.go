package glow_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
)

// emitN returns a seed function that emits n data points and finishes.
func emitN(n int) glow.NodeOpt {
	return glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
		for i := range n {
			emit(i)
		}
		return nil
	})
}

// counter returns a node function that counts and forwards incoming data.
// It is slow enough for other nodes to get their share of distributed data.
func counter(c *atomic.Int64) glow.NodeOpt {
	return glow.BasicFunc(func(_ context.Context, in any) (any, error) {
		c.Add(1)
		time.Sleep(time.Millisecond)
		return in, nil
	})
}

func addNode(t *testing.T, net *glow.Network, key string, opt ...glow.NodeOpt) {
	t.Helper()
	if _, err := net.AddNode(append(opt, glow.Key(key))...); err != nil {
		t.Fatalf("AddNode(%s): %v", key, err)
	}
}

func addLink(t *testing.T, net *glow.Network, from, to string) {
	t.Helper()
	if err := net.AddLink(from, to); err != nil {
		t.Fatalf("AddLink(%s, %s): %v", from, to, err)
	}
}

func start(t *testing.T, net *glow.Network) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := net.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("network did not finish in time")
	}
}

// checkShares verifies that all data was delivered once and every node got some of it.
func checkShares(t *testing.T, total int64, counts ...*atomic.Int64) {
	t.Helper()
	var sum int64
	for i, c := range counts {
		got := c.Swap(0)
		if got == 0 {
			t.Errorf("node %d received no data", i)
		}
		sum += got
	}
	if sum != total {
		t.Errorf("delivered %d data points, want %d", sum, total)
	}
}

func TestDistributorSeed(t *testing.T) {
	net := glow.New()
	var a, b, c atomic.Int64
	addNode(t, net, "seed", emitN(60), glow.Distributor())
	addNode(t, net, "a", counter(&a))
	addNode(t, net, "b", counter(&b))
	addNode(t, net, "c", counter(&c))
	addLink(t, net, "seed", "a")
	addLink(t, net, "seed", "b")
	addLink(t, net, "seed", "c")

	// links must be usable again in every new session
	for range 3 {
		start(t, net)
		checkShares(t, 60, &a, &b, &c)
	}
}

func TestDistributorTransit(t *testing.T) {
	net := glow.New()
	var mid, a, b atomic.Int64
	addNode(t, net, "seed", emitN(60))
	addNode(t, net, "mid", counter(&mid), glow.Distributor())
	addNode(t, net, "a", counter(&a))
	addNode(t, net, "b", counter(&b))
	addLink(t, net, "seed", "mid")
	addLink(t, net, "mid", "a")
	addLink(t, net, "mid", "b")

	for range 2 {
		start(t, net)
		checkShares(t, 60, &mid)
		checkShares(t, 60, &a, &b)
	}
}

func TestDistributorLinkAddedBetweenSessions(t *testing.T) {
	net := glow.New()
	var a, b atomic.Int64
	addNode(t, net, "seed", emitN(60), glow.Distributor())
	addNode(t, net, "a", counter(&a))
	addLink(t, net, "seed", "a")
	start(t, net)
	checkShares(t, 60, &a)

	addNode(t, net, "b", counter(&b))
	addLink(t, net, "seed", "b")
	start(t, net)
	checkShares(t, 60, &a, &b)
}

func TestBroadcasterRestart(t *testing.T) {
	net := glow.New()
	var a, b atomic.Int64
	addNode(t, net, "seed", emitN(20))
	addNode(t, net, "a", counter(&a))
	addNode(t, net, "b", counter(&b))
	addLink(t, net, "seed", "a")
	addLink(t, net, "seed", "b")

	for range 2 {
		start(t, net)
		checkShares(t, 20, &a)
		checkShares(t, 20, &b)
	}
}
