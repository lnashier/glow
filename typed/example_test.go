package typed_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/typed"
)

// Nodes with typed functions. Connecting words to show directly would not compile, as show receives numbers.
func Example() {
	net := glow.New()

	words, err1 := typed.AddSource(net, "words", func(_ context.Context, emit typed.Emit[string]) error {
		for _, word := range []string{"a", "bb", "ccc"} {
			if !emit(word) {
				return nil // the network is stopping
			}
		}
		return nil
	})
	lens, err2 := typed.AddFunc(net, "lens", func(_ context.Context, word string) (int, error) {
		return len(word), nil
	})
	show, err3 := typed.AddSink(net, "show", func(_ context.Context, n int) error {
		fmt.Println(n)
		return nil
	})
	if err := errors.Join(err1, err2, err3); err != nil {
		fmt.Println(err)
		return
	}
	if err := errors.Join(typed.Connect(net, words, lens), typed.Connect(net, lens, show)); err != nil {
		fmt.Println(err)
		return
	}

	if err := net.Start(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// 1
	// 2
	// 3
}

// Two nodes send a number back and forth. A cycle doesn't end on its own, so one of the nodes has to leave.
func Example_cycle() {
	net := glow.New()

	start, err1 := typed.AddSource(net, "start", func(_ context.Context, emit typed.Emit[int]) error {
		emit(1)
		return nil
	})
	double, err2 := typed.AddFunc(net, "double", func(_ context.Context, n int) (int, error) {
		if n > 20 {
			return 0, glow.ErrNodeGoingAway
		}
		return n * 2, nil
	})
	show, err3 := typed.AddFunc(net, "show", func(_ context.Context, n int) (int, error) {
		fmt.Println(n)
		return n, nil
	})
	if err := errors.Join(err1, err2, err3); err != nil {
		fmt.Println(err)
		return
	}
	err := errors.Join(
		typed.Connect(net, start, double),
		typed.Connect(net, double, show),
		typed.Connect(net, show, double),
	)
	if err != nil {
		fmt.Println(err)
		return
	}

	if err := net.Start(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// 2
	// 4
	// 8
	// 16
	// 32
}
