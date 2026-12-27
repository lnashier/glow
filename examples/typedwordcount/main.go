package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/help"
	"github.com/lnashier/glow/typed"
)

func main() {
	if err := run(); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run() error {
	net := glow.New(glow.PreventCycles())

	lines, err := typed.AddSource(net, "lines", readLines, glow.Distributor())
	if err != nil {
		return err
	}

	var total atomic.Int64
	count, err := typed.AddSink(net, "count", func(_ context.Context, n int) error {
		total.Add(int64(n))
		return nil
	})
	if err != nil {
		return err
	}

	// Lines are shared between the counters
	for i := range 4 {
		counter, err := typed.AddFunc(net, fmt.Sprintf("counter-%d", i+1), countWords)
		if err != nil {
			return err
		}
		if err = typed.Connect(net, lines, counter); err != nil {
			return err
		}
		if err = typed.Connect(net, counter, count); err != nil {
			return err
		}
	}

	if err = help.Draw(net, "bin/network.gv"); err != nil {
		return err
	}
	if err = net.Start(context.Background()); err != nil {
		return err
	}
	fmt.Println("Count:", total.Load())
	return help.Draw(net, "bin/network-tally.gv")
}

func readLines(_ context.Context, emit typed.Emit[string]) error {
	f, err := os.Open("test.txt")
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if !emit(scanner.Text()) {
			return nil
		}
	}
	return scanner.Err()
}

func countWords(_ context.Context, line string) (int, error) {
	return len(strings.Fields(line)), nil
}
