package glow_test

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
)

func TestKeysSeedsTerminals(t *testing.T) {
	net := glow.New()
	var c atomic.Int64
	for _, k := range []string{"seed", "mid", "last", "alone"} {
		addNode(t, net, k, counter(&c))
	}
	addLink(t, net, "seed", "mid")
	addLink(t, net, "mid", "last")

	keys := net.Keys()
	slices.Sort(keys)
	if want := []string{"alone", "last", "mid", "seed"}; !slices.Equal(keys, want) {
		t.Errorf("Keys() = %v, want %v", keys, want)
	}
	if got := net.Seeds(); !slices.Equal(got, []string{"seed"}) {
		t.Errorf("Seeds() = %v", got)
	}
	if got := net.Terminals(); !slices.Equal(got, []string{"last"}) {
		t.Errorf("Terminals() = %v", got)
	}
}

func TestReadsDuringModification(t *testing.T) {
	net := glow.New()
	var c atomic.Int64
	for _, k := range []string{"a", "b", "c", "d"} {
		addNode(t, net, k, counter(&c))
	}
	addLink(t, net, "a", "b")

	var wg sync.WaitGroup
	for range 4 {
		for _, f := range []func(){
			func() { net.Keys() },
			func() { net.Seeds() },
			func() { net.Terminals() },
			func() { _ = net.RemoveNode("missing") },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 5000 {
					f()
				}
			}()
		}
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("deadlock")
	}
}
