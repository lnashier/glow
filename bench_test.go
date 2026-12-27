package glow_test

import (
	"context"
	"runtime"
	"testing"

	"github.com/lnashier/glow"
)

// lineNet makes a network of three nodes passing n data points.
func lineNet(tb testing.TB, n int) *glow.Network {
	tb.Helper()
	net := glow.New()
	forward := glow.BasicFunc(func(_ context.Context, in any) (any, error) {
		return in, nil
	})
	for key, opt := range map[string]glow.NodeOpt{
		"seed": glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
			for range n {
				emit("data")
			}
			return nil
		}),
		"mid":  forward,
		"last": forward,
	} {
		if _, err := net.AddNode(opt, glow.Key(key)); err != nil {
			tb.Fatal(err)
		}
	}
	for _, link := range [][2]string{{"seed", "mid"}, {"mid", "last"}} {
		if err := net.AddLink(link[0], link[1], glow.Size(1024)); err != nil {
			tb.Fatal(err)
		}
	}
	return net
}

func BenchmarkLine(b *testing.B) {
	net := lineNet(b, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	if err := net.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
}

// Passing data should not allocate much, log messages in particular.
func TestAllocations(t *testing.T) {
	const items = 20000
	net := lineNet(t, items)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start(t, net)
	runtime.ReadMemStats(&after)
	if got := float64(after.Mallocs-before.Mallocs) / items; got > 5 {
		t.Errorf("%.1f allocations per data point, want at most 5", got)
	}
}
