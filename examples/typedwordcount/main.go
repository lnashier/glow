package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/typed"
)

func main() {
	serve := flag.Int("serve", 0, "count the same file again and again, and show the network on this port")
	flag.Parse()
	if err := run(*serve); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run(serve int) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	opt := []glow.NetworkOpt{glow.PreventCycles(), glow.StopOnDone(), glow.StopGracetime(time.Second)}

	read := readLines
	if serve > 0 {
		read = again(readLines)
		monitor := dashboard.NewMonitor()
		opt = append(opt, monitor.Option())
		show(serve, monitor)
	}
	net := glow.New(opt...)

	lines, err := typed.AddSource(net, "lines", read, glow.Distributor())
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

	if err = net.Draw("bin/network.gv"); err != nil {
		return err
	}
	if err = net.Start(ctx); err != nil {
		return err
	}
	fmt.Println("Count:", total.Load())
	return net.Draw("bin/network-tally.gv")
}

// again calls read again and again until the network is stopped, so that there is something to watch.
func again(read func(context.Context, typed.Emit[string]) error) func(context.Context, typed.Emit[string]) error {
	return func(ctx context.Context, emit typed.Emit[string]) error {
		for ctx.Err() == nil {
			if err := read(ctx, emit); err != nil {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
}

// show serves the dashboard on the port.
func show(port int, monitor *dashboard.Monitor) {
	http.Handle("/network/", http.StripPrefix("/network", monitor.Handler("typedwordcount")))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("watch it on http://%s/network/, and stop it with Ctrl+C\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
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
