package main

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
	"github.com/lnashier/glow/pipe/queuetest"
)

func connectForTest(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL is not set")
	}
	schema := "glow_test_" + strings.ToLower(t.Name()[strings.LastIndex(t.Name(), "/")+1:])
	db, err := connect(t.Context(), url, schema, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
		db.Close()
	})
	return db
}

const testLease = 5 * time.Second

func TestQueue(t *testing.T) {
	queuetest.Run(t, func(t *testing.T) pipe.Queue { return NewQueue(connectForTest(t), "test", testLease) })
}

func TestKeys(t *testing.T) {
	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
		db := connectForTest(t)
		return func() pipe.KeyedQueue { return NewQueue(db, "test", testLease) }
	})
}

// A message that can never be stored must not stop the ones that are published with it.
func TestBadMessage(t *testing.T) {
	q := NewQueue(connectForTest(t), "test", testLease)
	in := memqueue.New()
	for _, id := range []string{"a", "zero\x00", "b"} {
		if err := in.Publish(t.Context(), pipe.Message{ID: id, Body: []byte("1")}); err != nil {
			t.Fatal(err)
		}
	}
	p := pipe.New()
	numbers, bad := pipe.Decode(pipe.Consume(p, in), pipe.JSON[int]())
	bad.Redeliver(nil)
	saved, bad := pipe.Through(numbers, q, pipe.JSON[int]())
	bad.Redeliver(nil)
	saved.Redeliver(nil)
	err := p.Run(t.Context())
	if e, ok := errors.AsType[*pgconn.PgError](err); !ok || e.Code != "22021" {
		t.Errorf("got %v", err)
	}
	if n, err := q.Len(t.Context()); n == 0 || err != nil {
		t.Errorf("%d messages are stored, err %v", n, err)
	}
}

// When a process is gone, its message and the key go to another one after the lease. The old one can't settle it anymore.
func TestLeaseEnds(t *testing.T) {
	db := connectForTest(t)
	const lease = 400 * time.Millisecond
	gone, other := NewQueue(db, "test", lease), NewQueue(db, "test", lease)
	if err := gone.Publish(t.Context(), pipe.Message{ID: "1", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	all, err := gone.take(t.Context())
	if err != nil || len(all) != 1 {
		t.Fatalf("got %d messages, err %v", len(all), err)
	}
	time.Sleep(3 * lease)
	if got, err := other.take(t.Context()); len(got) != 0 || err != nil {
		t.Fatalf("got a message while its lease is extended, err %v", err)
	}
	gone.mu.Lock()
	clear(gone.held) // from now on, nothing extends the lease
	gone.mu.Unlock()
	time.Sleep(2 * lease)
	got, err := other.take(t.Context())
	if err != nil || len(got) != 1 || got[0].Attempt != 2 {
		t.Fatalf("got %v, err %v", got, err)
	}
	if err := all[0].Ack(t.Context()); !errors.Is(err, errNoLease) {
		t.Errorf("late ack returns %v", err)
	}
	if err := got[0].Ack(t.Context()); err != nil {
		t.Error(err)
	}
}

// The process was cut off for too long, and another one has the message. The step that is working on it is told to stop.
func TestTakenBack(t *testing.T) {
	const lease = 400 * time.Millisecond
	db := connectForTest(t)
	q, other := NewQueue(db, "test", lease), NewQueue(db, "test", lease)
	if err := q.Publish(t.Context(), pipe.Message{ID: "1", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	p := pipe.New()
	pipe.Consume(p, q).Capture(func(ctx context.Context, _ pipe.Message) error {
		defer func() { go p.Stop() }()
		select {
		case <-ctx.Done():
			t.Error("the message was taken back while its lease was extended")
			return nil
		case <-time.After(2 * lease):
		}
		if _, err := db.Exec(t.Context(), `UPDATE messages SET visible_at = now() - interval '1 second'`); err != nil {
			return err
		}
		if got, err := other.take(t.Context()); len(got) != 1 || err != nil {
			t.Errorf("the other process has got %d messages, err %v", len(got), err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * lease):
			t.Error("the step was not told that another process has the message")
		}
		return ctx.Err()
	})
	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := p.Stats()[0]; s.Lost != 1 || s.AckFailed != 0 {
		t.Errorf("got %+v", s)
	}
}

// An ack that takes longer than the lease, because it waits for a new connection, must not end the lease early.
func TestSlowAck(t *testing.T) {
	const lease = 400 * time.Millisecond
	first := connectForTest(t)
	config := first.Config()
	var slow atomic.Bool
	dial := config.ConnConfig.DialFunc
	config.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if slow.Load() {
			time.Sleep(4 * lease)
		}
		return dial(ctx, network, addr)
	}
	db, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	q, other := NewQueue(db, "test", lease), NewQueue(first, "test", lease)
	if err := q.Publish(t.Context(), pipe.Message{ID: "1", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	all, err := q.take(t.Context())
	if err != nil || len(all) != 1 {
		t.Fatalf("got %d messages, err %v", len(all), err)
	}
	used, err := db.Acquire(t.Context()) // so that the ack needs a new connection
	if err != nil {
		t.Fatal(err)
	}
	slow.Store(true)
	acked := make(chan error, 1)
	go func() { acked <- all[0].Ack(context.Background()) }()
	time.Sleep(lease / 8)
	used.Release()

	for {
		select {
		case err := <-acked:
			if err != nil {
				t.Error(err)
			}
			return
		case <-time.After(lease / 8):
			if got, err := other.take(t.Context()); len(got) > 0 || err != nil {
				t.Fatalf("got %d messages before the ack was done, err %v", len(got), err)
			}
		}
	}
}
