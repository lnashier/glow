// Ingest is a service that reads usage events from a queue, adds the price for each account, and stores them in a database.
// It runs until it is told to stop, and doesn't lose or duplicate events when something fails.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// Event is the use of the service by an account.
type Event struct {
	ID      string `json:"id"`
	Account string `json:"account"`
	Units   int    `json:"units"`

	receipt string // needed to delete the message from the queue
}

// PricedEvent is what is stored in the database.
type PricedEvent struct {
	Event
	Price int
}

func main() {
	addr := flag.String("addr", "localhost:0", "address to serve metrics and health on, a free port is used by default")
	draw := flag.String("draw", "", "save the drawing of the pipeline to this file, and exit")
	flag.Parse()

	if err := run(*addr, *draw); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run(addr, draw string) error {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	queue, accounts, db := newQueue(), newAccountAPI(), newDatabase()
	p := newPipeline(logger, queue, accounts, db)
	if draw != "" {
		return p.Draw(draw)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Metrics are served until events in progress are finished
	server, err := serve(addr, p)
	if err != nil {
		return err
	}
	defer server.Close()
	logger.Info("service is up", "metrics", "http://"+server.Addr+"/metrics")

	published := make(chan struct{})
	go func() {
		defer close(published)
		queue.publish(ctx)
	}()

	supervise(ctx, logger, p)

	<-published
	for _, s := range p.Stats() {
		logger.Info("step", "key", s.Step, "in", s.In, "out", s.Out, "retries", s.Retries, "failed", s.Failed,
			"busy", percent(s, s.Busy), "waiting", percent(s, s.Waiting), "blocked", percent(s, s.Blocked))
	}
	return checkEvents(logger, queue, db)
}

// supervise runs the pipeline until ctx is done. If it fails, for example because the queue is down, it is started again.
// Events that were in progress are not lost, as the queue delivers them again.
func supervise(ctx context.Context, logger *slog.Logger, p *pipe.Pipeline) {
	delay := pipe.Exponential(100*time.Millisecond, 10*time.Second)
	for failures := 1; ; failures++ {
		begin := time.Now()
		err := p.Run(ctx)
		if err == nil {
			logger.Info("pipeline has stopped")
			return
		}
		if errors.Is(err, glow.ErrGraceExceeded) {
			logger.Warn("pipeline was too slow to finish, events in progress stay in the queue")
			return
		}
		if time.Since(begin) > time.Minute {
			failures = 1 // it was fine for a while
		}
		d := delay(failures)
		logger.Error("pipeline has failed", "err", err, "restart", d)
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

func newPipeline(logger *slog.Logger, queue *queue, accounts *accountAPI, db *database) *pipe.Pipeline {
	p := pipe.New(
		// Events in progress are finished when the process is told to stop
		glow.StopOnDone(),
		glow.StopGracetime(10*time.Second),
		glow.Logger(logger),
	)

	messages := pipe.Read(p, queue.receiveAll, pipe.Key("receive"), pipe.Replicas(2))
	events, malformed := pipe.TryMap(messages, decode, pipe.Key("decode"))
	priced, unpriced := pipe.TryMap(events, accounts.price, pipe.Key("price"),
		pipe.Replicas(8),
		pipe.Rate(100, 100*time.Millisecond),
		pipe.Retry(4, pipe.Exponential(10*time.Millisecond, time.Second)),
	)

	// Events of an account are stored together. They are deleted from the queue only after that.
	batches := pipe.BatchBy(priced, accountOf, 50, 200*time.Millisecond, pipe.Key("batch"), pipe.MaxOpen(100))
	stored, unstored := pipe.TryMap(batches, store(db), pipe.Key("store"),
		pipe.Replicas(4),
		pipe.Retry(4, pipe.Exponential(10*time.Millisecond, time.Second)),
	)

	// Messages that can never be processed are moved away, otherwise the queue would deliver them forever
	rejected := pipe.MergeAs("rejected",
		malformed.Map(func(_ context.Context, f pipe.Failed[Message], emit pipe.Emit[Rejected]) error {
			emit(Rejected{f.Item.Receipt, f.Item.Body, f.Err.Error()})
			return nil
		}, pipe.Key("malformed")),
		unpriced.Map(func(_ context.Context, f pipe.Failed[Event], emit pipe.Emit[Rejected]) error {
			if !errors.Is(f.Err, errNoAccount) {
				// Not deleted, so the queue delivers it again
				logger.Warn("event is not priced", "event", f.Item.ID, "attempts", f.Attempts, "err", f.Err)
				return nil
			}
			emit(Rejected{f.Item.receipt, f.Item.ID, f.Err.Error()})
			return nil
		}, pipe.Key("unpriced")),
	).Map(db.reject, pipe.Key("reject"))

	unstored.Capture(func(_ context.Context, f pipe.Failed[pipe.KeyBatch[string, PricedEvent]]) error {
		logger.Warn("events are not stored", "account", f.Item.Key, "events", len(f.Item.Items), "err", f.Err)
		return nil
	}, pipe.Key("unstored"))

	done := pipe.MergeAs("done", stored, rejected)
	pipe.Batch(done, 10, 100*time.Millisecond, pipe.Key("batch-delete")).
		Capture(queue.delete, pipe.Key("delete"), pipe.Retry(4, pipe.Exponential(10*time.Millisecond, time.Second)))
	return p
}

func decode(_ context.Context, m Message, emit pipe.Emit[Event]) error {
	e := Event{receipt: m.Receipt}
	if err := json.Unmarshal([]byte(m.Body), &e); err != nil {
		return fmt.Errorf("bad event: %w", err)
	}
	emit(e)
	return nil
}

func accountOf(e PricedEvent) string {
	return e.Account
}

// store inserts a batch, and emits receipts of the stored events.
func store(db *database) func(context.Context, pipe.KeyBatch[string, PricedEvent], pipe.Emit[string]) error {
	return func(ctx context.Context, b pipe.KeyBatch[string, PricedEvent], emit pipe.Emit[string]) error {
		if err := db.insert(ctx, b.Items); err != nil {
			return err
		}
		for _, e := range b.Items {
			emit(e.receipt)
		}
		return nil
	}
}
