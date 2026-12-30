package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// Event is the use of the service by an account.
type Event struct {
	ID      string `json:"id"`
	Account string `json:"account"`
	Units   int64  `json:"units"`
}

// PricedEvent is what is stored.
type PricedEvent struct {
	Event
	Amount int64 `json:"amount"`
}

func accountOf(e PricedEvent) string { return e.Account }

// Rejected is a message that can't be processed.
type Rejected struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func rejectMessage(_ context.Context, f pipe.Failed[pipe.Message], emit pipe.Emit[Rejected]) error {
	emit(Rejected{f.Item.ID, f.Err.Error()})
	return nil
}

func rejectEvent(_ context.Context, f pipe.Failed[Event], emit pipe.Emit[Rejected]) error {
	emit(Rejected{f.Item.ID, f.Err.Error()})
	return nil
}

func hasNoAccount(f pipe.Failed[Event]) bool { return errors.Is(f.Err, errNoAccount) }

const (
	// An event that crashes the process does so as many times, and others that are in progress at the same time are set aside with it.
	// So there should not be too many of them. Outages don't count, see Uncounted.
	maxDeliveries = 20
	maxInFlight   = 200

	// mostDelay is how long an event waits at most until it is tried again.
	mostDelay = 10 * time.Second
)

// newPipeline returns the pipeline of one process.
func newPipeline(logger *slog.Logger, incoming, priced pipe.Queue, s *storeClient, mostDelay time.Duration) *pipe.Pipeline {
	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second), glow.Logger(logger))
	backoff := pipe.Exponential(10*time.Millisecond, time.Second)
	later := pipe.Exponential(100*time.Millisecond, mostDelay)

	messages := pipe.Consume(p, incoming, pipe.Key("receive"), pipe.MaxInFlight(maxInFlight))
	fresh, exhausted := pipe.MaxDeliveries(messages, maxDeliveries, pipe.Key("limit"))
	events, malformed := pipe.Decode(fresh, pipe.JSON[Event](), pipe.Key("decode"))
	withPrice, unpriced := pipe.TryMap(events, func(ctx context.Context, e Event, emit pipe.Emit[PricedEvent]) error {
		price, err := s.price(ctx, e.Account)
		if errors.Is(err, errNoAccount) {
			return pipe.Permanent(fmt.Errorf("%w: %s", err, e.Account)) // asking again will not help
		}
		if err != nil {
			return err
		}
		emit(PricedEvent{e, e.Units * price})
		return nil
	}, pipe.Key("price"), pipe.Replicas(8), pipe.Retry(4, backoff))
	unpriced.Filter(func(f pipe.Failed[Event]) bool { return !hasNoAccount(f) }, pipe.Key("price-later")).
		Redeliver(later, pipe.Key("unpriced"), pipe.Uncounted())

	// Any process can add a price. From here on, all the events of an account go to the same one, so two processes never change the
	// totals of an account at the same time.
	// If Kafka is down, the events wait here.
	saved, unreadable := pipe.Through(withPrice, priced, pipe.JSON[PricedEvent](), pipe.Key("share"),
		pipe.PartitionBy(accountOf), pipe.Retry(100, later), pipe.MaxInFlight(maxInFlight))

	batches := pipe.BatchBy(saved, accountOf, 100, 200*time.Millisecond, pipe.Key("batch"))
	pipe.TryCapture(batches, s.save, pipe.Key("store"), pipe.Replicas(4), pipe.Retry(4, backoff)).
		Redeliver(later, pipe.Key("unstored"), pipe.Uncounted())

	// If this ended the run, everything in progress would be done again
	pipe.TryCapture(pipe.MergeAs("rejected",
		exhausted.Map(rejectMessage, pipe.Key("exhausted")),
		malformed.Map(rejectMessage, pipe.Key("malformed")),
		unpriced.Filter(hasNoAccount, pipe.Key("no-account")).Map(rejectEvent, pipe.Key("closed")),
		unreadable.Map(rejectMessage, pipe.Key("unreadable")),
	), s.reject, pipe.Key("reject"), pipe.Retry(4, backoff)).
		Redeliver(later, pipe.Key("not-rejected"), pipe.Uncounted())
	return p
}

// supervise runs the pipeline until ctx is done. If it fails, for example because a permission is missing, it is started again.
func supervise(ctx context.Context, logger *slog.Logger, p *pipe.Pipeline) {
	delay := pipe.Exponential(100*time.Millisecond, mostDelay)
	for failures := 1; ; failures++ {
		begin := time.Now()
		err := p.Run(ctx)
		if err == nil || errors.Is(err, glow.ErrGraceExceeded) || ctx.Err() != nil {
			logger.Info("pipeline has stopped", "err", err)
			return
		}
		if time.Since(begin) > time.Minute {
			failures = 1 // it was fine for a while
		}
		logger.Error("pipeline has failed, it is started again", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay(failures)):
		}
	}
}
