package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

const storeSchema = `
CREATE TABLE accounts (
	id      text PRIMARY KEY,
	price   bigint NOT NULL,           -- of a unit
	units   bigint NOT NULL DEFAULT 0, -- totals of all the events
	amount  bigint NOT NULL DEFAULT 0,
	batches bigint NOT NULL DEFAULT 0
);
CREATE TABLE events (
	id      text PRIMARY KEY,
	account text NOT NULL REFERENCES accounts,
	units   bigint NOT NULL,
	amount  bigint NOT NULL
);
CREATE TABLE rejected (
	id     text PRIMARY KEY,
	reason text NOT NULL
);`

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

// store is the database of the service.
type store struct {
	db *pgxpool.Pool
}

var errNoAccount = errors.New("no such account")

func (s *store) price(ctx context.Context, e Event, emit pipe.Emit[PricedEvent]) error {
	var price int64
	err := s.db.QueryRow(ctx, `SELECT price FROM accounts WHERE id = $1`, e.Account).Scan(&price)
	if errors.Is(err, pgx.ErrNoRows) {
		return pipe.Permanent(fmt.Errorf("%w: %s", errNoAccount, e.Account)) // asking again will not help
	}
	if err != nil {
		return err
	}
	emit(PricedEvent{e, e.Units * price})
	return nil
}

// save stores the events of an account and adds them to its totals, both or none. An event can come more than once, so only the
// ones that are new are added.
func (s *store) save(ctx context.Context, b pipe.KeyBatch[string, PricedEvent]) error {
	var ids []string
	var units, amounts []int64
	for _, e := range b.Items {
		ids, units, amounts = append(ids, e.ID), append(units, e.Units), append(amounts, e.Amount)
	}
	_, err := s.db.Exec(ctx, `
		WITH added AS (
			INSERT INTO events (id, account, units, amount)
			SELECT id, $1, units, amount FROM unnest($2::text[], $3::bigint[], $4::bigint[]) AS e (id, units, amount)
			ON CONFLICT DO NOTHING
			RETURNING units, amount
		)
		UPDATE accounts SET
			units = accounts.units + coalesce((SELECT sum(units) FROM added), 0),
			amount = accounts.amount + coalesce((SELECT sum(amount) FROM added), 0),
			batches = batches + 1
		WHERE id = $1`, b.Key, ids, units, amounts)
	return err
}

func (s *store) reject(ctx context.Context, r rejected) error {
	_, err := s.db.Exec(ctx, `INSERT INTO rejected (id, reason) VALUES ($1, $2) ON CONFLICT DO NOTHING`, r.id, r.reason)
	return err
}

type rejected struct{ id, reason string }

func rejectMessage(_ context.Context, f pipe.Failed[pipe.Message], emit pipe.Emit[rejected]) error {
	emit(rejected{f.Item.ID, f.Err.Error()})
	return nil
}

func rejectEvent(_ context.Context, f pipe.Failed[Event], emit pipe.Emit[rejected]) error {
	emit(rejected{f.Item.ID, f.Err.Error()})
	return nil
}

func hasNoAccount(f pipe.Failed[Event]) bool { return errors.Is(f.Err, errNoAccount) }

func newPipeline(logger *slog.Logger, incoming, priced pipe.Queue, s *store) *pipe.Pipeline {
	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second), glow.Logger(logger))
	backoff := pipe.Exponential(10*time.Millisecond, time.Second)
	later := pipe.Exponential(100*time.Millisecond, 10*time.Second)

	messages := pipe.Consume(p, incoming, pipe.Key("receive"))
	fresh, exhausted := pipe.MaxDeliveries(messages, 20, pipe.Key("limit"))
	events, malformed := pipe.Decode(fresh, pipe.JSON[Event](), pipe.Key("decode"))
	withPrice, unpriced := pipe.TryMap(events, s.price, pipe.Key("price"), pipe.Replicas(8), pipe.Retry(4, backoff))
	unpriced.Filter(func(f pipe.Failed[Event]) bool { return !hasNoAccount(f) }, pipe.Key("price-later")).
		Redeliver(later, pipe.Key("unpriced"), pipe.Uncounted())

	// Any process can add a price. From here on, all the events of an account go to the same one. So its batches are larger, and
	// the processes don't wait for each other to update its totals.
	saved, unreadable := pipe.Through(withPrice, priced, pipe.JSON[PricedEvent](), pipe.Key("share"),
		pipe.PartitionBy(accountOf), pipe.Retry(4, backoff))
	batches := pipe.BatchBy(saved, accountOf, 100, 200*time.Millisecond, pipe.Key("batch"))
	pipe.TryCapture(batches, s.save, pipe.Key("store"), pipe.Replicas(4), pipe.Retry(4, backoff)).
		Redeliver(later, pipe.Key("unstored"), pipe.Uncounted())

	pipe.MergeAs("rejected",
		exhausted.Map(rejectMessage, pipe.Key("exhausted")),
		malformed.Map(rejectMessage, pipe.Key("malformed")),
		unpriced.Filter(hasNoAccount, pipe.Key("no-account")).Map(rejectEvent, pipe.Key("closed")),
		unreadable.Map(rejectMessage, pipe.Key("unreadable")),
	).Capture(s.reject, pipe.Key("reject"), pipe.Retry(4, backoff))
	return p
}

// supervise runs the pipeline until ctx is done. If it fails, for example because the database is down, it is started again.
func supervise(ctx context.Context, logger *slog.Logger, p *pipe.Pipeline) {
	delay := pipe.Exponential(100*time.Millisecond, 5*time.Second)
	for failures := 1; ; failures++ {
		begin := time.Now()
		err := p.Run(ctx)
		if err == nil || errors.Is(err, glow.ErrGraceExceeded) {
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
