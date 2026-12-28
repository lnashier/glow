// Ownqueue shows how to use a queue that Glow doesn't know. See adapter.go.
package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// Order is what is in the messages.
type Order struct {
	ID     string
	Amount int
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	service := &Service{}
	queue := &Adapter{service}

	for i := range 100 {
		id := fmt.Sprintf("o%d", i+1)
		if err := queue.Publish(ctx, pipe.Message{ID: id, Body: fmt.Appendf(nil, `{"ID": %q, "Amount": %d}`, id, i)}); err != nil {
			return err
		}
	}

	p := pipe.New(glow.StopGracetime(10 * time.Second))
	orders, unreadable := pipe.Decode(pipe.Consume(p, queue), pipe.JSON[Order]())
	unstored := pipe.TryCapture(orders, func(context.Context, Order) error {
		if rand.IntN(5) == 0 {
			return errors.New("database is busy")
		}
		return nil
	}, pipe.Key("store"), pipe.Replicas(4))
	unstored.Redeliver(pipe.Exponential(10*time.Millisecond, time.Second), pipe.Uncounted())
	unreadable.Redeliver(nil)

	// The queue could get more messages at any time, so the pipeline doesn't end by itself
	go func() {
		for service.Len() > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		_ = p.Stop()
	}()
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
