package pipe_test

import (
	"context"
	"testing"

	"github.com/lnashier/glow/pipe"
)

// BenchmarkSteps passes data through three steps that do no work, so it shows the cost of a step.
func BenchmarkSteps(b *testing.B) {
	pass := func(_ context.Context, in int, emit pipe.Emit[int]) error {
		emit(in)
		return nil
	}
	for name, opt := range map[string][]pipe.StepOpt{
		"plain":    nil,
		"replicas": {pipe.Replicas(4)},
	} {
		b.Run(name, func(b *testing.B) {
			p := pipe.New()
			pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
				for i := range b.N {
					emit(i)
				}
				return nil
			}).Map(pass, opt...).Map(pass, opt...).Map(pass, opt...).Capture(func(context.Context, int) error {
				return nil
			})
			b.ReportAllocs()
			b.ResetTimer()
			if err := p.Run(context.Background()); err != nil {
				b.Fatal(err)
			}
		})
	}
}
