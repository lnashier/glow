// Postgres is a service that keeps its queues and its data in PostgreSQL. It reads usage events from a queue, adds the price for
// each account, and stores them with the totals of the account.
//
// This file starts three processes of the service, kills one of them, and checks that every event is counted once. The queue
// is in queue.go, and the service in service.go.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lnashier/glow/pipe"
)

const (
	schema = "glow_example" // everything is in this schema, and it is deleted at the start
	lease  = 2 * time.Second
)

func main() {
	events := flag.Int("events", 10_000, "number of events")
	worker := flag.Bool("worker", false, "run one process of the service, used by the example itself")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		fmt.Println("err: set DATABASE_URL to a PostgreSQL database, see README.md")
		os.Exit(1)
	}
	run := func() error { return demo(ctx, url, *events) }
	if *worker {
		run = func() error { return work(ctx, url) }
	}
	if err := run(); err != nil && ctx.Err() == nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

// connect returns connections that use the schema. It can create the schema again, with empty tables.
func connect(ctx context.Context, url, schema string, create bool) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	config.MaxConns = 16
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.ConnConfig.RuntimeParams["application_name"] = schema
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil || !create {
		return db, err
	}
	if _, err := db.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE; CREATE SCHEMA "+schema+";"+queueSchema+storeSchema, pgx.QueryExecModeSimpleProtocol); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// work is one process of the service.
func work(ctx context.Context, url string) error {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil)).With("process", os.Getpid())
	db, err := connect(ctx, url, schema, false)
	if err != nil {
		return err
	}
	defer db.Close()
	p := newPipeline(logger, NewQueue(db, "incoming", lease), NewQueue(db, "priced", lease), &store{db})
	supervise(ctx, logger, p)
	return nil
}

func demo(ctx context.Context, url string, events int) error {
	db, err := connect(ctx, url, schema, true)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(ctx, `INSERT INTO accounts (id, price) SELECT 'a' || n, 1 + n % 3 FROM generate_series(0, 19) n`); err != nil {
		return err
	}
	incoming, priced := NewQueue(db, "incoming", lease), NewQueue(db, "priced", lease)

	var workers []*exec.Cmd
	defer func() {
		for _, w := range workers {
			_ = w.Process.Kill()
			_ = w.Wait()
		}
	}()
	for range 3 {
		w := exec.Command(os.Args[0], "-worker")
		w.Stdout, w.Stderr = os.Stdout, os.Stderr
		if err := w.Start(); err != nil {
			return err
		}
		workers = append(workers, w)
	}

	begin := time.Now()
	want, err := publish(ctx, incoming, events)
	if err != nil {
		return err
	}
	fmt.Printf("%d events are published, killing process %d\n", events, workers[0].Process.Pid)
	if err := workers[0].Process.Kill(); err != nil {
		return err
	}

	for left := 1; left > 0; {
		a, err := incoming.Len(ctx)
		if err != nil {
			return err
		}
		// An event is in the second queue before it leaves the first one, so look at them in this order
		b, err := priced.Len(ctx)
		if err != nil {
			return err
		}
		left = a + b
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	fmt.Printf("queues are empty after %v\n", time.Since(begin).Round(100*time.Millisecond))

	for _, w := range workers[1:] {
		if w.Process.Signal(syscall.SIGTERM) != nil {
			_ = w.Process.Kill() // not every system has signals
			_ = w.Wait()
			continue
		}
		if err := w.Wait(); err != nil {
			return fmt.Errorf("process %d: %w", w.Process.Pid, err)
		}
	}
	_ = workers[0].Wait()
	workers = nil
	return want.check(ctx, db)
}

// totals is what the database should have in the end.
type totals struct {
	events, units, rejected int64
}

// publish adds events to the queue. Some of them can't be processed, and some are published twice.
func publish(ctx context.Context, q *Queue, n int) (want totals, err error) {
	var all []pipe.Message
	for i := range n {
		e := Event{ID: fmt.Sprintf("e%d", i), Account: fmt.Sprintf("a%d", i%20), Units: int64(1 + i%9)}
		if i%100 == 7 {
			e.Account = "closed"
		}
		body, err := json.Marshal(e)
		if err != nil {
			return want, err
		}
		if i%100 == 8 {
			body = body[:len(body)/2]
		}
		if i%100 == 7 || i%100 == 8 {
			want.rejected++
		} else {
			want.events++
			want.units += e.Units
		}
		m := pipe.Message{ID: e.ID, Body: body}
		all = append(all, m)
		if i%50 == 0 {
			all = append(all, m)
		}
	}
	for part := range slices.Chunk(all, 500) {
		if err := q.Publish(ctx, part...); err != nil {
			return want, err
		}
	}
	return want, nil
}

func (want totals) check(ctx context.Context, db *pgxpool.Pool) error {
	var got totals
	var wrong, batches int64
	err := db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM events), (SELECT sum(units) FROM accounts), (SELECT count(*) FROM rejected),
			(SELECT count(*) FROM accounts a JOIN (SELECT account, sum(units) units, sum(amount) amount FROM events GROUP BY account) e
				ON e.account = a.id WHERE e.units <> a.units OR e.amount <> a.amount OR e.amount <> e.units * a.price),
			(SELECT sum(batches) FROM accounts)`).Scan(&got.events, &got.units, &got.rejected, &wrong, &batches)
	if err != nil {
		return err
	}
	fmt.Printf("%d events are stored in %d batches, %d are rejected\n", got.events, batches, got.rejected)
	if got != want || wrong > 0 {
		return fmt.Errorf("got %+v, want %+v, %d accounts have wrong totals", got, want, wrong)
	}
	fmt.Println("every event is counted once")
	return nil
}
