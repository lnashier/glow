package pipe_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

func TestEdges(t *testing.T) {
	p := pipe.New()
	in := pipe.Read(p, numbers(3), pipe.Key("read"))
	ok, bad := pipe.TryMap(in, slow(0), pipe.Key("try"), pipe.Replicas(3))
	saved, unreadable := pipe.Through(ok, memqueue.New(), pipe.JSON[int](), pipe.Key("save"))
	unreadable.Capture(ignore, pipe.Key("unreadable"))
	bad.Capture(ignore, pipe.Key("reject"))
	pipe.MergeAs("merge", saved, saved, in).Capture(stopAfter(p, 1, func(context.Context, int) {}), pipe.Key("store"))

	want := []pipe.Edge{
		{From: "read", To: "try"},
		{From: "try", To: "save"},
		{From: "save", To: "save-receive", Queue: true},
		{From: "save-receive", To: "save-decode"},
		{From: "save-decode", To: "unreadable", Failed: true},
		{From: "try", To: "reject", Failed: true},
		{From: "save-decode", To: "merge"},
		{From: "read", To: "merge"},
		{From: "merge", To: "store"},
	}
	if got := p.Edges(); !slices.Equal(got, want) {
		t.Errorf("\n got %v\nwant %v", got, want)
	}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Edges(); !slices.Equal(got, want) {
		t.Errorf("after the run:\n got %v\nwant %v", got, want)
	}
	// Every end is a step of Stats
	for _, e := range want {
		for _, key := range []string{e.From, e.To} {
			if !slices.ContainsFunc(p.Stats(), func(s pipe.StepStats) bool { return s.Step == key }) {
				t.Errorf("%s has no stats", key)
			}
		}
	}
}
