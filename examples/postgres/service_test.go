package main

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"
)

// The database closes all connections again and again while three copies of the service work. No event may be lost or counted
// twice.
func TestConnectionsLost(t *testing.T) {
	const events, copies, outages = 5000, 3, 8
	db := connectForTest(t)
	schema := db.Config().ConnConfig.RuntimeParams["search_path"]
	again := func(what string, f func() error) {
		t.Helper()
		var err error
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if err = f(); err == nil {
				return
			}
		}
		t.Fatalf("%s: %v", what, err)
	}
	if _, err := db.Exec(t.Context(), `INSERT INTO accounts (id, price) SELECT 'a' || n, 1 + n % 3 FROM generate_series(0, 19) n`); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	logger := slog.New(slog.DiscardHandler)
	var wg sync.WaitGroup
	for range copies {
		own, err := connect(ctx, os.Getenv("DATABASE_URL"), schema, false)
		if err != nil {
			t.Fatal(err)
		}
		defer own.Close()
		p := newPipeline(logger, NewQueue(own, "incoming", lease), NewQueue(own, "priced", lease), &store{own})
		wg.Go(func() { supervise(ctx, logger, p) })
	}

	incoming, priced := NewQueue(db, "incoming", lease), NewQueue(db, "priced", lease)
	var want totals
	again("publish", func() (err error) {
		want, err = publish(ctx, incoming, 0, events)
		return err
	})
	closed := 0
	for range outages {
		time.Sleep(150 * time.Millisecond)
		var n int
		again("close connections", func() error {
			return db.QueryRow(ctx, `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
				WHERE application_name = $1 AND pid <> pg_backend_pid()`, schema).Scan(&n)
		})
		closed += n
	}
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		left := 0
		again("count", func() error {
			left = 0
			for _, q := range []*Queue{incoming, priced} {
				n, err := q.Len(ctx)
				if err != nil {
					return err
				}
				left += n
			}
			return nil
		})
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d messages are left", left)
		}
	}
	stop()
	wg.Wait()
	if err := want.check(t.Context(), db); err != nil {
		t.Error(err)
	}
	t.Logf("%d connections were closed", closed)
}
