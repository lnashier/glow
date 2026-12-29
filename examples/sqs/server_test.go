package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/queuetest"
)

// These tests need a server, see README.md. They create queues with names that start with glow-test-, and delete them.

// newServerQueue creates an empty queue, and returns a function that connects to it.
func newServerQueue(t *testing.T, fifo bool) func() *Queue {
	t.Helper()
	if os.Getenv("SQS_ENDPOINT") == "" {
		t.Skip("SQS_ENDPOINT is not set")
	}
	client, err := connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	url, err := createQueue(t.Context(), client, "glow-test-", fifo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := deleteQueue(client, url); err != nil {
			t.Error(err)
		}
	})
	return func() *Queue {
		q, err := NewQueue(client, url, leastLease)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
}

func TestServer(t *testing.T) {
	t.Parallel()
	for _, fifo := range []bool{false, true} {
		t.Run(fmt.Sprintf("fifo=%t", fifo), func(t *testing.T) {
			t.Parallel()
			queuetest.Run(t, func(t *testing.T) pipe.Queue { return newServerQueue(t, fifo)() })
		})
	}
}

func TestServerKeys(t *testing.T) {
	t.Parallel()
	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
		connect := newServerQueue(t, true)
		return func() pipe.KeyedQueue { return connect() }
	})
}

// A process is gone without a word. Its messages, and the key, go to another one after the lease.
func TestServerCrash(t *testing.T) {
	t.Parallel()
	connect := newServerQueue(t, true)
	gone, other := connect(), connect()
	mustPublish(t, gone, messages(3, "k")...)
	begin := time.Now()
	if got := get(t, gone, 3, 10*time.Second); len(got) != 3 {
		t.Fatalf("got %d messages", len(got))
	}
	if early := get(t, other, 1, leastLease*3/2); len(early) > 0 {
		t.Fatalf("got %s after %v, while its lease is extended", early[0].ID, time.Since(begin))
	}
	gone.mu.Lock()
	clear(gone.held)
	gone.mu.Unlock()
	if got := get(t, other, 3, 2*leastLease); len(got) != 3 || got[0].Attempt != 2 {
		t.Errorf("got %v", got)
	}
}

// What the README says about FIFO queues.
func TestServerFIFO(t *testing.T) {
	t.Parallel()
	q := newServerQueue(t, true)()
	all := messages(12, "k")
	mustPublish(t, q, all...)
	mustPublish(t, q, pipe.Message{ID: "other", Key: "o"})

	// No more than 10 messages of a key at a time, and others don't wait
	var first []delivery
	others := 0
	for _, d := range get(t, q, 13, 3*time.Second) {
		if d.Item.Key == "k" {
			first = append(first, d)
			continue
		}
		others++
		if err := d.Ack(t.Context()); err != nil {
			t.Error(err)
		}
	}
	if len(first) != 10 || others != 1 {
		t.Fatalf("got %d messages of the key, and %d others", len(first), others)
	}

	// A delay holds up the whole key
	begin := time.Now()
	for i, d := range first {
		if i > 0 {
			if err := d.Ack(t.Context()); err != nil {
				t.Error(err)
			}
		} else if err := d.Release(context.Background(), pipe.Redelivery{After: 3 * time.Second}); err != nil {
			t.Error(err)
		}
	}
	rest := get(t, q, 3, 10*time.Second)
	if len(rest) != 3 || time.Since(begin) < 2*time.Second {
		t.Errorf("got %d messages after %v", len(rest), time.Since(begin))
	}
	for _, d := range rest {
		if err := d.Ack(t.Context()); err != nil {
			t.Error(err)
		}
	}

	// An ID that was used before is dropped, although the message is done
	mustPublish(t, q, all[5], pipe.Message{ID: "new", Key: "k"})
	if got := get(t, q, 2, 3*time.Second); len(got) != 1 || got[0].ID != "new" {
		t.Errorf("got %v", got)
	}
}
