package glow_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lnashier/glow"
)

// A network of three nodes. For pipelines like this one, package pipe needs less code and checks the types.
func Example() {
	net := glow.New()

	nodes := []struct {
		key string
		f   glow.NodeOpt
	}{
		{"words", glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
			for _, word := range []string{"a", "bb", "ccc"} {
				emit(word)
			}
			return nil
		})},
		{"upper", glow.BasicFunc(func(_ context.Context, data any) (any, error) {
			return strings.ToUpper(data.(string)), nil
		})},
		{"print", glow.BasicFunc(func(_ context.Context, data any) (any, error) {
			fmt.Println(data)
			return nil, nil
		})},
	}
	for _, n := range nodes {
		if _, err := net.AddNode(glow.Key(n.key), n.f); err != nil {
			fmt.Println(err)
			return
		}
	}
	if err := errors.Join(net.AddLink("words", "upper"), net.AddLink("upper", "print")); err != nil {
		fmt.Println(err)
		return
	}

	if err := net.Start(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// A
	// BB
	// CCC
}

// A distributor shares its data between the next nodes, instead of sending all of it to each of them.
func ExampleDistributor() {
	net := glow.New()
	var total atomic.Int64
	worker := glow.BasicFunc(func(_ context.Context, data any) (any, error) {
		total.Add(int64(data.(int)))
		return nil, nil
	})

	_, err1 := net.AddNode(glow.Key("numbers"), glow.Distributor(), glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
		for n := 1; n <= 100; n++ {
			emit(n)
		}
		return nil
	}))
	_, err2 := net.AddNode(glow.Key("worker-1"), worker)
	_, err3 := net.AddNode(glow.Key("worker-2"), worker)
	err := errors.Join(err1, err2, err3,
		net.AddLink("numbers", "worker-1"),
		net.AddLink("numbers", "worker-2"),
	)
	if err != nil {
		fmt.Println(err)
		return
	}

	if err := net.Start(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(total.Load())
	// Output: 5050
}

// A StreamFunc sees all the data, so it can emit a result when the input ends.
func ExampleStreamFunc() {
	net := glow.New()

	_, err1 := net.AddNode(glow.Key("numbers"), glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
		for _, n := range []int{3, 9, 4} {
			emit(n)
		}
		return nil
	}))
	_, err2 := net.AddNode(glow.Key("largest"), glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
		var seen []int
		for data := range in {
			seen = append(seen, data.(int))
		}
		// The channel is also closed when the run is cut short. The data is incomplete then.
		if ctx.Err() == nil && len(seen) > 0 {
			emit(slices.Max(seen))
		}
		return nil
	}))
	_, err3 := net.AddNode(glow.Key("print"), glow.BasicFunc(func(_ context.Context, data any) (any, error) {
		fmt.Println(data)
		return nil, nil
	}))
	err := errors.Join(err1, err2, err3, net.AddLink("numbers", "largest"), net.AddLink("largest", "print"))
	if err != nil {
		fmt.Println(err)
		return
	}

	if err := net.Start(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output: 9
}

// Middleware measures every node without changing its function.
func ExampleMiddleware() {
	var calls atomic.Int64
	count := func(node string, next glow.NodeFunc) glow.NodeFunc {
		return func(ctx context.Context, data any, emit func(any)) error {
			begin := time.Now()
			err := next(ctx, data, emit)
			if node == "store" {
				calls.Add(1)
				_ = time.Since(begin) // send it to a metrics library
			}
			return err
		}
	}
	net := glow.New(glow.Middleware(count))

	_, err1 := net.AddNode(glow.Key("numbers"), glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
		for n := range 5 {
			emit(n)
		}
		return nil
	}))
	_, err2 := net.AddNode(glow.Key("store"), glow.BasicFunc(func(context.Context, any) (any, error) {
		return nil, nil
	}))
	if err := errors.Join(err1, err2, net.AddLink("numbers", "store")); err != nil {
		fmt.Println(err)
		return
	}

	if err := net.Start(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(calls.Load(), "calls")
	// Output: 5 calls
}
