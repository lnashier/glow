package queueserver

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
	"github.com/lnashier/glow/pipe/queuetest"
)

func start(t *testing.T, q pipe.Queue, lease time.Duration) *Client {
	s := New(q, lease)
	server := httptest.NewServer(s)
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return NewClient(server.URL, lease)
}

func TestClient(t *testing.T) {
	queuetest.Run(t, func(t *testing.T) pipe.Queue { return start(t, memqueue.New(), 2*time.Second) })
}

func TestKeyedClients(t *testing.T) {
	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
		c := start(t, memqueue.New(), 5*time.Second)
		return func() pipe.KeyedQueue { return NewClient(c.url, c.lease) }
	})
}

func TestFull(t *testing.T) {
	c := start(t, memqueue.New(memqueue.MaxMessages(1)), time.Second)
	if err := c.Publish(context.Background(), pipe.Message{}, pipe.Message{}); !errors.Is(err, pipe.ErrQueueFull) {
		t.Errorf("got %v", err)
	}
}

// A message comes back if its client is gone, and stays away as long as the client is there.
func TestLease(t *testing.T) {
	const lease = 2 * time.Second // a busy machine can stand still for longer than a short one
	q := memqueue.New()
	c := start(t, q, lease)
	if err := c.Publish(context.Background(), pipe.Message{ID: "gone"}, pipe.Message{ID: "there"}); err != nil {
		t.Fatal(err)
	}
	var leases []leased
	for len(leases) < 2 {
		var more []leased
		if err := c.call(context.Background(), "lease", request{c.id}, &more); err != nil {
			t.Fatal(err)
		}
		leases = append(leases, more...)
	}
	h := c.hold(leases[1].Receipt)

	ctx, cancel := context.WithTimeout(context.Background(), 2*lease)
	defer cancel()
	var got []string
	if err := c.Receive(ctx, func(d pipe.Delivery[pipe.Message]) bool {
		got = append(got, d.ID)
		if d.Attempt != 2 {
			t.Errorf("got attempt %d, want 2", d.Attempt)
		}
		return d.Ack(context.Background()) == nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "gone" {
		t.Errorf("got %v, want only the one without a client", got)
	}
	if err := h.ack(context.Background()); err != nil || q.Len() != 0 {
		t.Errorf("got %v, %d messages are left", err, q.Len())
	}
}
