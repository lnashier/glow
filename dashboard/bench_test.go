package dashboard

import (
	"context"
	"fmt"
	"testing"

	"github.com/lnashier/glow"
)

// benchmark passes items from several nodes to one.
func benchmark(b *testing.B, from int, opt ...glow.NetworkOpt) {
	n := glow.New(opt...)
	add := func(key string, f nodeFunc) {
		if _, err := n.AddNode(glow.Key(key), glow.EmitFunc(f)); err != nil {
			b.Fatal(err)
		}
	}
	add("end", func(context.Context, any, func(any)) error { return nil })
	for i := range from {
		key := fmt.Sprint("feed", i)
		add(key, func(_ context.Context, _ any, emit func(any)) error {
			for range b.N / from {
				emit(1)
			}
			return nil
		})
		if err := n.AddLink(key, "end"); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	if err := n.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkMonitor(b *testing.B) {
	for _, from := range []int{1, 8} {
		b.Run(fmt.Sprintf("without/%d", from), func(b *testing.B) { benchmark(b, from) })
		b.Run(fmt.Sprintf("with/%d", from), func(b *testing.B) { benchmark(b, from, NewMonitor().Option()) })
	}
}
