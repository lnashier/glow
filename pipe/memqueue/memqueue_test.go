package memqueue_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
	"github.com/lnashier/glow/pipe/queuetest"
)

func TestQueue(t *testing.T) {
	queuetest.Run(t, func(*testing.T) pipe.Queue { return memqueue.New() })
}

func TestMaxMessages(t *testing.T) {
	ctx := context.Background()
	q := memqueue.New(memqueue.MaxMessages(2))
	if err := q.Publish(ctx, pipe.Message{}, pipe.Message{}, pipe.Message{}); !errors.Is(err, pipe.ErrQueueFull) {
		t.Errorf("got %v", err)
	}
	if err := q.Publish(ctx, pipe.Message{}, pipe.Message{}); err != nil || q.Len() != 2 {
		t.Errorf("got %v and %d messages", err, q.Len())
	}
	if err := q.Publish(ctx, pipe.Message{}); !errors.Is(err, pipe.ErrQueueFull) {
		t.Errorf("got %v", err)
	}
}

// Messages are delivered exactly when they should be, also in simulated time.
func TestReleaseAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		q := memqueue.New()
		if err := q.Publish(ctx, pipe.Message{ID: "1"}); err != nil {
			t.Fatal(err)
		}
		begin := time.Now()
		var got []time.Duration
		err := q.Receive(ctx, func(d pipe.Delivery[pipe.Message]) bool {
			got = append(got, time.Since(begin))
			if d.Attempt == 3 {
				_ = d.Ack(ctx)
				cancel()
				return true
			}
			_ = d.Release(ctx, pipe.Redelivery{After: time.Hour})
			return true
		})
		if want := "[0s 1h0m0s 2h0m0s]"; err != nil || fmt.Sprint(got) != want || q.Len() != 0 {
			t.Errorf("got %v and %v, want %s, %d messages left", err, got, want, q.Len())
		}
	})
}

func Example() {
	type Order struct{ ID, Customer string }

	queue := memqueue.New()
	_ = queue.Publish(context.Background(), pipe.Message{ID: "o1", Body: []byte(`{"ID": "o1", "Customer": "Ann"}`)})

	p := pipe.New()
	orders, unreadable := pipe.Decode(pipe.Consume(p, queue), pipe.JSON[Order]())
	orders.Take(1).Capture(func(_ context.Context, o Order) error {
		fmt.Println(o.ID, o.Customer)
		return nil
	})
	unreadable.Redeliver(nil)
	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	fmt.Println(queue.Len(), "left")
	// Output:
	// o1 Ann
	// 0 left
}
