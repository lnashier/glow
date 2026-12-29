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
	// SQS counts every delivery, so Uncounted has no effect. Together with the delay, this is enough for an outage of about an hour.
	// After that, healthy events would be rejected. In return, an event that crashes the process can do so as many times.
	maxDeliveries = 100
	mostDelay     = time.Minute

	// Each message in progress has a lease to extend, and a call for that costs money
	maxInFlight = 200
)

// newPipeline returns the pipeline of one process. The queue in the middle must be a FIFO queue.
func newPipeline(logger *slog.Logger, incoming, priced pipe.Queue, s *storeClient) *pipe.Pipeline {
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
		Redeliver(later, pipe.Key("unpriced"))

	// Any process can add a price. From here on, all the events of an account go to the same one, so two processes never change the
	// totals of an account at the same time.
	// If SQS is down, the events wait here. They are delivered only once then, and not again after each failure.
	saved, unreadable := pipe.Through(withPrice, priced, pipe.JSON[PricedEvent](), pipe.Key("share"),
		pipe.PartitionBy(accountOf), pipe.Retry(maxDeliveries, later), pipe.MaxInFlight(maxInFlight))

	// SQS hands out no more than 10 messages of an account at a time, so larger batches would only wait
	batches := pipe.BatchBy(saved, accountOf, maxBatch, 20*time.Millisecond, pipe.Key("batch"))
	pipe.TryCapture(batches, s.save, pipe.Key("store"), pipe.Replicas(4), pipe.Retry(4, backoff)).
		Redeliver(later, pipe.Key("unstored"))

	// If this ended the run, everything in progress would go back to the queue, and that counts as a delivery
	pipe.TryCapture(pipe.MergeAs("rejected",
		exhausted.Map(rejectMessage, pipe.Key("exhausted")),
		malformed.Map(rejectMessage, pipe.Key("malformed")),
		unpriced.Filter(hasNoAccount, pipe.Key("no-account")).Map(rejectEvent, pipe.Key("closed")),
		unreadable.Map(rejectMessage, pipe.Key("unreadable")),
	), s.reject, pipe.Key("reject"), pipe.Retry(4, backoff)).
		Redeliver(later, pipe.Key("not-rejected"))
	return p
}

// supervise runs the pipeline until ctx is done. If it fails, for example because a permission is missing, it is started again.
// Everything in progress goes back to the queue then, and that counts as a delivery. So it must not happen too often in an outage.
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
