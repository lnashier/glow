package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lnashier/glow/pipe"
)

// queueSchema is one table for all queues.
//
// A message can be received when visible_at has passed. Receiving it moves visible_at into the future and sets the owner, and
// that is the lease. If the owner crashes, nobody moves visible_at again, and the message can be received by others.
const queueSchema = `
CREATE TABLE messages (
	seq        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	queue      text NOT NULL,
	id         text NOT NULL,
	key        text NOT NULL,
	headers    jsonb NOT NULL,
	body       bytea NOT NULL,
	attempts   int NOT NULL DEFAULT 0,
	visible_at timestamptz NOT NULL DEFAULT now(),
	owner      text,
	receipt    uuid
);
CREATE INDEX ON messages (queue, visible_at, seq);
CREATE INDEX ON messages (queue, key) WHERE owner IS NOT NULL AND key <> '';`

const (
	maxLease  = 100                   // messages for one query
	pollEvery = 50 * time.Millisecond // how often to look for messages when there are none
)

// Queue is a queue in a table. It keeps messages with the same key in one process at a time.
type Queue struct {
	db    *pgxpool.Pool
	name  string
	owner string // tells the processes apart
	lease time.Duration

	mu        sync.Mutex
	held      map[string]*holding // messages in progress by receipt
	extending bool
}

// holding tells how long a message in progress belongs to this process.
type holding struct {
	until time.Time
	taken context.Context
	lose  context.CancelFunc
}

var _ pipe.KeyedQueue = (*Queue)(nil) // the compiler tells what is missing

// NewQueue returns the queue with the name. When a process crashes, its messages are delivered again after the lease.
func NewQueue(db *pgxpool.Pool, name string, lease time.Duration) *Queue {
	return &Queue{db: db, name: name, owner: rand.Text(), lease: lease, held: make(map[string]*holding)}
}

// KeepsKeys returns true, see the query in take.
func (q *Queue) KeepsKeys() bool { return true }

// Publish stores all the messages, or none of them.
func (q *Queue) Publish(ctx context.Context, messages ...pipe.Message) error {
	if len(messages) == 0 {
		return nil
	}
	var ids, keys, headers []string
	var bodies [][]byte
	for _, m := range messages {
		if m.ID == "" {
			m.ID = rand.Text()
		}
		if m.Headers == nil {
			m.Headers = map[string]string{}
		}
		if m.Body == nil {
			m.Body = []byte{} // nil would be NULL
		}
		h, err := json.Marshal(m.Headers)
		if err != nil {
			return pipe.Permanent(err)
		}
		ids, keys, headers, bodies = append(ids, m.ID), append(keys, m.Key), append(headers, string(h)), append(bodies, m.Body)
	}
	_, err := q.db.Exec(ctx, `
		INSERT INTO messages (queue, id, key, headers, body)
		SELECT $1, id, key, headers::jsonb, body FROM unnest($2::text[], $3::text[], $4::text[], $5::bytea[]) AS m (id, key, headers, body)`,
		q.name, ids, keys, headers, bodies)
	if err != nil {
		err = fmt.Errorf("publish to %s: %w", q.name, err)
	}
	if e, ok := errors.AsType[*pgconn.PgError](err); ok && (e.Code[:2] == "22" || e.Code[:2] == "54") {
		// The data is not allowed or too large, such as an ID with a zero byte. It will not be better next time
		return pipe.Permanent(err)
	}
	return err
}

// Receive asks for messages until ctx is done.
func (q *Queue) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	for ctx.Err() == nil {
		messages, err := q.take(context.WithoutCancel(ctx)) // it is short, and canceling it could leave messages without a holder
		if err != nil {
			return fmt.Errorf("receive from %s: %w", q.name, err)
		}
		for i, m := range messages {
			if !emit(m) {
				// This message and the ones after it still belong to the queue
				for _, m := range messages[i:] {
					err = errors.Join(err, m.Release(context.WithoutCancel(ctx), pipe.Redelivery{Uncounted: true}))
				}
				return err
			}
		}
		if len(messages) == 0 {
			select {
			case <-ctx.Done():
			case <-time.After(pollEvery):
			}
		}
	}
	return nil
}

// take leases messages. It leaves out the ones with a key that another process is working on.
//
// Two processes could pick the same free key at the same moment, each with another message. So only one of them can take
// messages at a time, and none while leases are extended. The lock has to be a statement of its own, because a statement
// doesn't see what others have done since it began.
func (q *Queue) take(ctx context.Context) (all []pipe.Delivery[pipe.Message], err error) {
	ctx, cancel := context.WithTimeout(ctx, q.lease)
	defer cancel()
	begin := time.Now()
	leases := make(map[string]*holding)
	err = pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, q.name); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			WITH free AS (
				SELECT seq FROM messages m
				WHERE queue = $1 AND visible_at <= statement_timestamp() AND (key = '' OR NOT EXISTS (
					SELECT FROM messages o
					WHERE o.queue = $1 AND o.key = m.key AND o.key <> '' AND o.owner IS NOT NULL AND o.owner <> $2
						AND o.visible_at > statement_timestamp()))
				ORDER BY visible_at, seq LIMIT $3
				FOR UPDATE SKIP LOCKED
			)
			UPDATE messages m
			SET owner = $2, receipt = gen_random_uuid(), attempts = attempts + 1, visible_at = statement_timestamp() + $4
			FROM free WHERE m.seq = free.seq
			RETURNING m.receipt::text, m.attempts, m.id, m.key, m.headers, m.body`,
			q.name, q.owner, maxLease, q.lease)
		if err != nil {
			return err
		}
		var receipt string
		var attempt int
		var m pipe.Message
		_, err = pgx.ForEachRow(rows, []any{&receipt, &attempt, &m.ID, &m.Key, &m.Headers, &m.Body}, func() error {
			receipt := receipt
			l := &holding{until: begin.Add(q.lease)}
			l.taken, l.lose = context.WithCancel(context.Background())
			leases[receipt] = l
			all = append(all, pipe.Delivery[pipe.Message]{
				Item:    m,
				ID:      m.ID,
				Attempt: attempt,
				Ack:     func(ctx context.Context) error { return q.ack(ctx, receipt) },
				Release: func(ctx context.Context, r pipe.Redelivery) error { return q.release(ctx, receipt, r) },
				Context: l.taken,
			})
			m = pipe.Message{} // the next row must not use the same map and body
			return nil
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	q.hold(leases)
	return all, nil
}

// hold extends the leases of the messages until ack or release is done, and that can be long after Receive has returned.
func (q *Queue) hold(leases map[string]*holding) {
	q.mu.Lock()
	defer q.mu.Unlock()
	maps.Copy(q.held, leases)
	if !q.extending && len(q.held) > 0 {
		q.extending = true
		go q.extend()
	}
}

func (q *Queue) extend() {
	for {
		time.Sleep(q.lease / 4)
		q.mu.Lock()
		receipts := slices.Collect(maps.Keys(q.held))
		if len(receipts) == 0 {
			q.extending = false
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()

		// If it fails, there is time for a few more tries. A lease that has ended can't be extended, as another process may
		// have the message or its key by now
		begin := time.Now()
		var extended []string
		ctx, cancel := context.WithTimeout(context.Background(), q.lease/4)
		err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, q.name); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `
				UPDATE messages SET visible_at = statement_timestamp() + $3
				WHERE queue = $1 AND owner = $2 AND receipt = ANY($4::uuid[]) AND visible_at > statement_timestamp()
				RETURNING receipt::text`,
				q.name, q.owner, q.lease, receipts)
			if err != nil {
				return err
			}
			extended, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		cancel()
		q.renew(receipts, extended, err, begin)
	}
}

// renew notes which leases were extended at the time begin. If one of the others has ended, the message may be with another
// process, so there is no use in working on it.
func (q *Queue) renew(asked, extended []string, err error, begin time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err == nil {
		for _, r := range extended {
			if l := q.held[r]; l != nil {
				l.until = begin.Add(q.lease)
			}
		}
	}
	for _, r := range asked {
		l := q.held[r]
		if l == nil {
			continue // it is settled already
		}
		if err == nil && !l.until.Equal(begin.Add(q.lease)) || time.Now().After(l.until) {
			l.lose()
		}
	}
}

func (q *Queue) letGo(receipt string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if l := q.held[receipt]; l != nil {
		l.lose() // to clean up, it makes no difference anymore
		delete(q.held, receipt)
	}
}

var errNoLease = errors.New("the lease has ended, the message is delivered again")

func (q *Queue) ack(ctx context.Context, receipt string) error {
	return q.settle(ctx, `DELETE FROM messages WHERE queue = $1 AND owner = $2 AND receipt = $3`, receipt)
}

func (q *Queue) release(ctx context.Context, receipt string, r pipe.Redelivery) error {
	attempt := 0
	if r.Uncounted {
		attempt = 1
	}
	return q.settle(ctx, `
		UPDATE messages
		SET owner = NULL, receipt = NULL, visible_at = statement_timestamp() + $4, attempts = attempts - $5
		WHERE queue = $1 AND owner = $2 AND receipt = $3`, receipt, r.After, attempt)
}

// settle ends a lease. The lease is extended meanwhile, as this can take long when the connection is slow. After an error, nobody
// extends it anymore, so the message is delivered again.
func (q *Queue) settle(ctx context.Context, sql, receipt string, args ...any) error {
	defer q.letGo(receipt)
	tag, err := q.db.Exec(ctx, sql, append([]any{q.name, q.owner, receipt}, args...)...)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNoLease
	}
	return err
}

// Len returns the number of messages in the queue, including the ones in progress.
func (q *Queue) Len(ctx context.Context) (n int, err error) {
	err = q.db.QueryRow(ctx, `SELECT count(*) FROM messages WHERE queue = $1`, q.name).Scan(&n)
	return n, err
}
