package flow_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lnashier/glow/flow"
)

func readN(n int) func(context.Context, func(any)) error {
	return func(_ context.Context, emit func(any)) error {
		for i := range n {
			emit(i)
		}
		return nil
	}
}

func isEven(in any) bool {
	return in.(int)%2 == 0
}

func TestSequential(t *testing.T) {
	var got []any
	err := flow.Sequential().
		Read(readN(10)).
		Filter(isEven).
		Collect(func(out []any) { got = out }, func(a, b any) int { return a.(int) - b.(int) }).
		Run(context.Background()).
		Error()
	if err != nil {
		t.Fatal(err)
	}
	if want := []any{0, 2, 4, 6, 8}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSequentialDistributorReplicas(t *testing.T) {
	got := 0
	err := flow.Sequential().
		Read(readN(100), flow.Distributor()).
		Filter(isEven, flow.Replicas(4)).
		Count(func(num int) { got = num }).
		Run(context.Background()).
		Error()
	if err != nil {
		t.Fatal(err)
	}
	if got != 50 {
		t.Errorf("counted %d, want 50", got)
	}
}

func TestPlanUnknownConnection(t *testing.T) {
	err := flow.New().
		Step(flow.StepKey("read"), flow.Read(readN(1))).
		Step(flow.StepKey("count"), flow.Count(func(int) {}), flow.Connection("missing")).
		Run(context.Background()).
		Error()
	if err == nil {
		t.Error("want an error for a connection to an unknown step")
	}
}
