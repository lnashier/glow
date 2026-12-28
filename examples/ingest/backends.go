package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

// The queue, the API and the database are kept in memory, so that there is nothing to install.
// They behave like the real ones: they take time, and fail now and then.

// Message is what the queue delivers.
type Message struct {
	ID      string
	Body    string
	Attempt int
}

// queue delivers messages at least once, like most of the hosted queues. It is a [pipe.Source].
// A received message is hidden for a while, and delivered again unless it is deleted by then.
type queue struct {
	mu        sync.Mutex
	published int
	messages  map[string]string    // body by ID
	attempts  map[string]int       // number of deliveries
	hidden    map[string]time.Time // when to deliver the message again
	ready     []string             // messages to deliver
	begin     time.Time
}

const (
	hideFor  = 2 * time.Second // an event usually takes much less than that
	pollWait = 200 * time.Millisecond
)

var errQueueDown = errors.New("queue is down")

func newQueue() *queue {
	return &queue{
		messages: make(map[string]string),
		attempts: make(map[string]int),
		hidden:   make(map[string]time.Time),
		begin:    time.Now(),
	}
}

// publish adds about 500 events per second until ctx is done. Some of them can't be processed.
func (q *queue) publish(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		q.mu.Lock()
		for range 10 {
			q.published++
			id := fmt.Sprintf("e%d", q.published)
			e := Event{ID: id, Account: fmt.Sprintf("a%d", rand.IntN(20)), Units: 1 + rand.IntN(9)}
			if rand.IntN(100) == 0 {
				e.Account = "closed"
			}
			body, _ := json.Marshal(e)
			if rand.IntN(100) == 0 {
				body = body[:len(body)/2]
			}
			q.messages[id] = string(body)
			q.ready = append(q.ready, id)
		}
		q.mu.Unlock()
	}
}

// Receive delivers messages until it is told to stop, or the queue is down.
func (q *queue) Receive(ctx context.Context, emit func(pipe.Delivery[Message]) bool) error {
	for {
		messages, err := q.receive(ctx, 10)
		if err != nil {
			return err
		}
		for _, m := range messages {
			if !emit(pipe.Delivery[Message]{
				Item:    m,
				ID:      m.ID,
				Attempt: m.Attempt,
				Ack:     func(ctx context.Context) error { return q.delete(ctx, m.ID) },
				Release: func(ctx context.Context, r pipe.Redelivery) error { return q.release(ctx, m.ID, r) },
			}) {
				return nil // the rest will be delivered again
			}
		}
	}
}

// receive returns up to n messages. If there are none, it waits for a while.
func (q *queue) receive(ctx context.Context, n int) ([]Message, error) {
	for deadline := time.Now().Add(pollWait); ; {
		if err := pause(ctx, 2*time.Millisecond); err != nil {
			return nil, err
		}
		messages, err := q.take(n)
		if err != nil || len(messages) > 0 || time.Now().After(deadline) {
			return messages, err
		}
	}
}

func (q *queue) take(n int) ([]Message, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	now := time.Now()
	if up := now.Sub(q.begin); up > time.Second && up < 1200*time.Millisecond {
		return nil, errQueueDown
	}
	for id, until := range q.hidden {
		if now.After(until) {
			delete(q.hidden, id)
			q.ready = append(q.ready, id)
		}
	}
	var messages []Message
	for len(q.ready) > 0 && len(messages) < n {
		id := q.ready[0]
		q.ready = q.ready[1:]
		if body, ok := q.messages[id]; ok {
			q.attempts[id]++
			messages = append(messages, Message{id, body, q.attempts[id]})
			q.hidden[id] = now.Add(hideFor)
		}
	}
	return messages, nil
}

// delete is called when a message is done. If it fails, the message is delivered again, and that does no harm.
func (q *queue) delete(ctx context.Context, id string) error {
	if err := q.request(ctx); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.messages, id)
	delete(q.attempts, id)
	delete(q.hidden, id)
	return nil
}

// release is called when a message has to be delivered again.
func (q *queue) release(ctx context.Context, id string, r pipe.Redelivery) error {
	if err := q.request(ctx); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.messages[id]; !ok {
		return nil // it was delivered twice, and the other one is done
	}
	q.hidden[id] = time.Now().Add(r.After)
	if r.Uncounted {
		q.attempts[id]--
	}
	return nil
}

func (q *queue) request(ctx context.Context) error {
	if err := pause(ctx, 2*time.Millisecond); err != nil {
		return err
	}
	if rand.IntN(20) == 0 {
		return errors.New("queue is busy")
	}
	return nil
}

var errNoAccount = errors.New("no such account")

// accountAPI knows the price of a unit for each account.
type accountAPI struct {
	prices map[string]int
}

func newAccountAPI() *accountAPI {
	prices := make(map[string]int)
	for i := range 20 {
		prices[fmt.Sprintf("a%d", i)] = 1 + i%3
	}
	return &accountAPI{prices}
}

func (a *accountAPI) price(ctx context.Context, e Event, emit pipe.Emit[PricedEvent]) error {
	if err := pause(ctx, 5*time.Millisecond); err != nil {
		return err
	}
	if rand.IntN(20) == 0 {
		return errors.New("account API is busy")
	}
	price, ok := a.prices[e.Account]
	if !ok {
		// Asking again will not help
		return pipe.Permanent(fmt.Errorf("%w: %s", errNoAccount, e.Account))
	}
	emit(PricedEvent{Event: e, Price: price * e.Units})
	return nil
}

// Rejected is a message that can't be processed.
type Rejected struct {
	ID     string
	Item   string
	Reason string
}

// database stores each event once, no matter how many times it is inserted.
// That matters, as the queue can deliver an event again, and an insert that has failed may still have been done.
type database struct {
	mu         sync.Mutex
	events     map[string]PricedEvent
	rejected   map[string]Rejected
	duplicates int
}

func newDatabase() *database {
	return &database{events: make(map[string]PricedEvent), rejected: make(map[string]Rejected)}
}

func (d *database) insert(ctx context.Context, b pipe.KeyBatch[string, PricedEvent]) error {
	if err := pause(ctx, 10*time.Millisecond); err != nil {
		return err
	}
	failure := rand.IntN(20)
	if failure == 0 {
		return errors.New("database is busy")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range b.Items {
		if _, ok := d.events[e.ID]; ok {
			d.duplicates++
			continue
		}
		d.events[e.ID] = e
	}
	if failure == 1 {
		return errors.New("connection to the database is lost")
	}
	return nil
}

// reject stores a message that can't be processed.
func (d *database) reject(ctx context.Context, r Rejected) error {
	if err := pause(ctx, 2*time.Millisecond); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rejected[r.ID] = r
	return nil
}

// checkEvents makes sure that every published event is stored, rejected, or still in the queue.
func checkEvents(logger *slog.Logger, q *queue, d *database) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()

	var lost []string
	for i := range q.published {
		id := fmt.Sprintf("e%d", i+1)
		_, stored := d.events[id]
		_, rejected := d.rejected[id]
		_, queued := q.messages[id]
		switch {
		case stored && rejected:
			return fmt.Errorf("event %s is both stored and rejected", id)
		case !stored && !rejected && !queued:
			lost = append(lost, id)
		}
	}
	logger.Info("events", "published", q.published, "stored", len(d.events), "rejected", len(d.rejected),
		"left in the queue", len(q.messages), "duplicates skipped", d.duplicates)
	if len(lost) > 0 {
		return fmt.Errorf("%d events are lost: %v", len(lost), lost)
	}
	revenue := make(map[string]int)
	for _, e := range d.events {
		revenue[e.Account] += e.Price
	}
	accounts := slices.SortedFunc(maps.Keys(revenue), func(a, b string) int { return revenue[b] - revenue[a] })
	for _, a := range accounts[:min(3, len(accounts))] {
		logger.Info("top account", "account", a, "revenue", revenue[a])
	}
	return nil
}

// pause stands for the time a request takes.
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
