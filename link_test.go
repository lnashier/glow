package glow_test

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lnashier/glow"
)

func TestRemovedLinkIsNotACycle(t *testing.T) {
	net := glow.New(glow.PreventCycles())
	for _, k := range []string{"a", "b", "c"} {
		addNode(t, net, k, counter(&atomic.Int64{}))
	}
	addLink(t, net, "a", "b")
	addLink(t, net, "b", "c")
	if err := net.AddLink("c", "a"); !errors.Is(err, glow.ErrCyclesNotAllowed) {
		t.Fatalf("AddLink: %v, want %v", err, glow.ErrCyclesNotAllowed)
	}
	if err := net.RemoveLink("a", "b"); err != nil {
		t.Fatal(err)
	}
	addLink(t, net, "c", "a")
	// adding the link back would make the cycle now
	if err := net.AddLink("a", "b"); !errors.Is(err, glow.ErrCyclesNotAllowed) {
		t.Errorf("AddLink: %v, want %v", err, glow.ErrCyclesNotAllowed)
	}
}

func TestAddLinkBack(t *testing.T) {
	for _, opt := range [][]glow.NodeOpt{nil, {glow.Distributor()}} {
		net := glow.New()
		var a, b atomic.Int64
		addNode(t, net, "seed", append(opt, emitN(40))...)
		addNode(t, net, "a", counter(&a))
		addNode(t, net, "b", counter(&b))
		addLink(t, net, "seed", "a")
		addLink(t, net, "seed", "b")
		start(t, net)
		a.Store(0)
		b.Store(0)

		if err := net.RemoveLink("seed", "a"); err != nil {
			t.Fatal(err)
		}
		addLink(t, net, "seed", "a")
		if err := net.AddLink("seed", "a"); !errors.Is(err, glow.ErrLinkAlreadyExists) {
			t.Errorf("AddLink: %v, want %v", err, glow.ErrLinkAlreadyExists)
		}
		if got := len(net.Links()); got != 2 {
			t.Errorf("network has %d links, want 2", got)
		}

		start(t, net)
		if len(opt) > 0 {
			checkShares(t, 40, &a, &b)
		} else {
			checkShares(t, 40, &a)
			checkShares(t, 40, &b)
		}
	}
}
