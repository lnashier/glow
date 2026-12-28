// Ownqueue shows how to use a queue that Glow doesn't know. See adapter.go.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/dashboard"
)

// Order is what is in the messages.
type Order struct {
	ID     string
	Amount int
}

func main() {
	serve := flag.Int("serve", 0, "go on to publish orders, and show the pipeline on this port")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *serve); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, serve int) error {
	service := &Service{}
	queue := &Adapter{service}

	if err := publish(ctx, queue, 0, 100); err != nil {
		return err
	}

	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second))
	orders, unreadable := pipe.Decode(pipe.Consume(p, queue, pipe.Key("receive")), pipe.JSON[Order](), pipe.Key("decode"))
	unstored := pipe.TryCapture(orders, func(context.Context, Order) error {
		if rand.IntN(5) == 0 {
			return errors.New("database is busy")
		}
		return nil
	}, pipe.Key("store"), pipe.Replicas(4))
	unstored.Redeliver(pipe.Exponential(10*time.Millisecond, time.Second), pipe.Uncounted(), pipe.Key("unstored"))
	unreadable.Redeliver(nil, pipe.Key("unreadable"))

	// The queue could get more messages at any time, so the pipeline doesn't end by itself
	go func() {
		if serve > 0 {
			for n := 100; publish(ctx, queue, n, 5) == nil; n += 5 {
				time.Sleep(10 * time.Millisecond)
			}
		}
		for service.Len() > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		_ = p.Stop()
	}()
	if serve > 0 {
		show(serve, p)
	}
	if err := p.Run(ctx); err != nil {
		return err
	}
	for _, s := range p.Stats() {
		if s.Step == "store" {
			fmt.Printf("%d orders stored, %d of them were delivered again\n", s.In-s.Failed, s.Failed)
		}
	}
	return nil
}

// publish adds n orders to the queue. It returns an error when ctx is done.
func publish(ctx context.Context, queue pipe.Queue, first, n int) error {
	for i := first; i < first+n; i++ {
		id := fmt.Sprintf("o%d", i+1)
		if err := queue.Publish(ctx, pipe.Message{ID: id, Body: fmt.Appendf(nil, `{"ID": %q, "Amount": %d}`, id, i)}); err != nil {
			return err
		}
	}
	return nil
}

// show serves the dashboard of the pipeline on the port.
func show(port int, p *pipe.Pipeline) {
	http.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("ownqueue", p)))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("watch it on http://%s/pipeline/, and stop it with Ctrl+C\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
}
