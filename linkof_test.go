package glow_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/lnashier/glow"
)

// Every kind of node knows the link of an item, in the function and in the middleware.
func TestLinkOf(t *testing.T) {
	var mu sync.Mutex
	got := make(map[string]bool)
	note := func(ctx context.Context, where, node string, data any) {
		from := "none"
		if l, ok := glow.LinkOf(ctx); ok {
			from = l.From()
			if l.To() != node {
				t.Errorf("%s of %s: link goes to %s", where, node, l.To())
			}
			if data != nil && data != from {
				t.Errorf("%s of %s: item of %v has the link of %s", where, node, data, from)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		got[where+" "+node+" from "+from] = true
	}
	net := glow.New(glow.Middleware(func(node string, next glow.NodeFunc) glow.NodeFunc {
		return func(ctx context.Context, data any, emit func(any)) error {
			note(ctx, "middleware", node, data)
			return next(ctx, data, emit)
		}
	}))
	send := func(node string) glow.NodeOpt { // sends its own key
		return glow.EmitFunc(func(ctx context.Context, data any, emit func(any)) error {
			note(ctx, "function", node, data)
			emit(node)
			return nil
		})
	}
	done := false
	for key, f := range map[string]glow.NodeOpt{
		"seed1": send("seed1"),
		"seed2": glow.BasicFunc(func(ctx context.Context, _ any) (any, error) {
			note(ctx, "function", "seed2", nil)
			if done {
				return nil, glow.ErrSeedingDone
			}
			done = true
			return "seed2", nil
		}),
		"emit": send("emit"),
		"basic": glow.BasicFunc(func(ctx context.Context, data any) (any, error) {
			note(ctx, "function", "basic", data)
			return "basic", nil
		}),
		"stream": glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
			note(ctx, "function", "stream", nil)
			for range in {
				emit("stream")
			}
			return nil
		}),
		"end": send("end"),
	} {
		if _, err := net.AddNode(glow.Key(key), f); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range [][2]string{{"seed1", "emit"}, {"seed2", "emit"}, {"emit", "basic"}, {"basic", "stream"}, {"stream", "end"}, {"seed1", "end"}} {
		if err := net.AddLink(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // also in the next session
		clear(got)
		done = false
		if err := net.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, w := range []string{"function", "middleware"} {
			for _, n := range []string{"seed1 from none", "seed2 from none", "emit from seed1", "emit from seed2", "basic from emit",
				"stream from none", "end from stream", "end from seed1"} {
				want = append(want, w+" "+n)
			}
		}
		slices.Sort(want)
		var all []string
		for k := range got {
			all = append(all, k)
		}
		slices.Sort(all)
		if !slices.Equal(all, want) {
			t.Errorf("\n got %q\nwant %q", all, want)
		}
	}
	if _, ok := glow.LinkOf(context.Background()); ok {
		t.Error("there is a link outside of a node function")
	}
}

func TestPausedAndDistributor(t *testing.T) {
	net := glow.New()
	f := glow.EmitFunc(func(context.Context, any, func(any)) error { return nil })
	for key, opt := range map[string][]glow.NodeOpt{"a": {f, glow.Distributor()}, "b": {f}} {
		if _, err := net.AddNode(append(opt, glow.Key(key))...); err != nil {
			t.Fatal(err)
		}
	}
	if err := net.AddLink("a", "b"); err != nil {
		t.Fatal(err)
	}
	a, _ := net.Node("a")
	b, _ := net.Node("b")
	if !a.Distributor() || b.Distributor() {
		t.Errorf("got %v and %v", a.Distributor(), b.Distributor())
	}
	l, _ := net.Link("a", "b")
	if l.Paused() {
		t.Error("paused from the start")
	}
	if err := net.PauseLink("a", "b"); err != nil || !l.Paused() {
		t.Errorf("not paused, err %v", err)
	}
	if err := net.ResumeLink("a", "b"); err != nil || l.Paused() {
		t.Errorf("still paused, err %v", err)
	}
}
