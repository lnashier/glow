package glow_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
)

// A removed link is gone, except in drawings. It doesn't matter if the network is purged.
func TestRemovedLink(t *testing.T) {
	net := glow.New()
	var c atomic.Int64
	addNode(t, net, "a", emitN(3))
	addNode(t, net, "b", counter(&atomic.Int64{}))
	addNode(t, net, "c", counter(&c))
	addLink(t, net, "a", "b")
	addLink(t, net, "b", "c")
	addLink(t, net, "a", "c")
	if err := net.RemoveNode("b"); !errors.Is(err, glow.ErrNodeIsConnected) {
		t.Errorf("RemoveNode of a connected node: %v", err)
	}
	if err := net.RemoveLink("a", "b"); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(slices.Values(net.Seeds())); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("Seeds: %v, want a and b", got)
	}
	if err := net.RemoveLink("b", "c"); err != nil {
		t.Fatal(err)
	}

	if got := net.Seeds(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("Seeds: %v, want a", got)
	}
	if got := net.Terminals(); !slices.Equal(got, []string{"c"}) {
		t.Errorf("Terminals: %v, want c", got)
	}
	if n, in, out := len(net.Links()), len(net.Ingress("c")), len(net.Egress("a")); n != 1 || in != 1 || out != 1 {
		t.Errorf("%d links, %d to c, %d from a, want 1 of each", n, in, out)
	}
	draw := func() string {
		data, err := glow.DOT(net)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if !strings.Contains(draw(), `"a" -> "b"`) {
		t.Error("removed link should be drawn")
	}

	if err := net.RemoveNode("b"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	if strings.Contains(draw(), `"b"`) {
		t.Error("removed node is still drawn")
	}
	start(t, net)
	if c.Load() != 3 {
		t.Errorf("c received %d, want 3", c.Load())
	}

	// Purge deletes what is left of removed links, and nodes without links
	if err := net.RemoveLink("a", "c"); err != nil {
		t.Fatal(err)
	}
	if err := net.Purge(); err != nil {
		t.Fatal(err)
	}
	if n := len(net.Nodes()); n != 0 {
		t.Errorf("%d nodes after Purge, want 0", n)
	}
}

// Links of a distributor share a buffer. Its size must not depend on the order of links.
func TestDistributorSize(t *testing.T) {
	const size = 50
	for name, tc := range map[string]struct {
		sizes  []int
		remove string
		want   int // size of the buffer
	}{
		"largest first":   {sizes: []int{size, 0}, want: size},
		"largest last":    {sizes: []int{0, size}, want: size},
		"same":            {sizes: []int{size, size}, want: size},
		"none":            {sizes: []int{0, 0}, want: 0},
		"largest removed": {sizes: []int{0, size}, remove: "w1", want: 0},
	} {
		t.Run(name, func(t *testing.T) {
			net := glow.New()
			var emitted atomic.Int64
			addNode(t, net, "seed", glow.Distributor(), endless(&emitted))
			stuck := glow.BasicFunc(func(ctx context.Context, _ any) (any, error) {
				<-ctx.Done()
				return nil, nil
			})
			addNode(t, net, "w0", stuck)
			addNode(t, net, "w1", stuck)
			for i, key := range []string{"w0", "w1"} {
				if err := net.AddLink("seed", key, glow.Size(tc.sizes[i])); err != nil {
					t.Fatal(err)
				}
			}
			if tc.remove != "" {
				if err := net.RemoveLink("seed", tc.remove); err != nil {
					t.Fatal(err)
				}
				if err := net.RemoveNode(tc.remove); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				emitted.Store(0)
				done := run(context.Background(), net)
				time.Sleep(50 * time.Millisecond)
				// Each worker takes one item, and up to two are on the way
				if got := int(emitted.Load()); got < tc.want || got > tc.want+4 {
					t.Errorf("emitted %d, want about %d", got, tc.want)
				}
				_ = net.Stop()
				if err := wait(t, done); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// A node in a cycle may have to receive its own data before it can send more.
func TestCycleDoesNotBlock(t *testing.T) {
	const rounds = 500
	countdown := func(done *atomic.Int64) glow.NodeOpt {
		return glow.EmitFunc(func(_ context.Context, data any, emit func(any)) error {
			if n := data.(int); n > 0 {
				emit(n - 1)
				return nil
			}
			done.Add(1)
			return glow.ErrNodeGoingAway
		})
	}
	seed := glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
		emit(rounds)
		return nil
	})
	forward := glow.BasicFunc(func(_ context.Context, data any) (any, error) { return data, nil })
	streamed := glow.StreamFunc(func(_ context.Context, in <-chan any, emit func(any)) error {
		for data := range in {
			emit(data)
		}
		return nil
	})

	for name, links := range map[string][][2]string{
		"self":   {{"seed", "count"}, {"count", "count"}},
		"node":   {{"seed", "count"}, {"count", "forward"}, {"forward", "count"}},
		"stream": {{"seed", "count"}, {"count", "stream"}, {"stream", "count"}},
	} {
		t.Run(name, func(t *testing.T) {
			var done atomic.Int64
			net := glow.New()
			nodes := map[string]glow.NodeOpt{"seed": seed, "count": countdown(&done), "forward": forward, "stream": streamed}
			for _, link := range links {
				for _, key := range link {
					if _, err := net.Node(key); err != nil {
						addNode(t, net, key, nodes[key])
					}
				}
				addLink(t, net, link[0], link[1])
			}
			if err := wait(t, run(context.Background(), net)); err != nil {
				t.Fatal(err)
			}
			if done.Load() != 1 {
				t.Error("data did not go around the cycle")
			}
		})
	}
}
