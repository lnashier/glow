package main

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// direct calls a handler without a network, so that it works with simulated time.
type direct struct {
	http.Handler
	fails func() bool
}

func (d direct) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	time.Sleep(5 * time.Millisecond)
	if d.fails() {
		return nil, errors.New("connection refused")
	}
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	if d.fails() {
		return nil, errors.New("connection reset") // it is done, but nobody knows
	}
	return w.Result(), nil
}

// Three copies of the service work while something is wrong. Every event has to be counted once.
func TestService(t *testing.T) {
	const outage = 30 * time.Minute
	// down is true for the time of the outage, once the first events are done
	down := func(done int, since func() time.Duration) bool { return done > 0 && since() < outage }
	sometimes := func(int, func() time.Duration) bool { return rand.IntN(20) == 0 }
	for name, tc := range map[string]struct {
		// These tell when calls fail
		store, first, second func(done int, since func() time.Duration) bool
		least, most          time.Duration
	}{
		"nothing is wrong":        {most: 20 * time.Second},
		"calls fail now and then": {store: sometimes, first: sometimes, second: sometimes, most: 10 * time.Minute},
		// Healthy events must not be rejected
		"store is down for half an hour": {store: down, least: outage, most: outage + 3*time.Minute},
		"SQS is down for half an hour":   {first: down, second: down, least: outage, most: outage + 3*time.Minute},
		// The first queue goes on to deliver messages, but nobody can do anything with them
		"second queue is down for half an hour": {second: down, least: outage, most: outage + 3*time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			simulated(t, func(t *testing.T) {
				const events = 400
				fake1, fake2, s := newFake(false), newFake(true), newStore()
				want, err := publish(t.Context(), newTestQueue(t, fake1), 0, events)
				if err != nil {
					t.Fatal(err)
				}

				begin := time.Now()
				since := sync.OnceValue(time.Now) // the outage begins with the first call
				when := func(f func(int, func() time.Duration) bool) func() bool {
					return func() bool {
						return f != nil && f(s.count(), func() time.Duration { return time.Since(since()) })
					}
				}
				for f, broken := range map[*fake]func() bool{fake1: when(tc.first), fake2: when(tc.second)} {
					f.poll = 250 * time.Millisecond // less to do for the long tests
					f.before = func(string, request) (int, string) {
						time.Sleep(10 * time.Millisecond)
						if broken() {
							return 503, "ServiceUnavailable"
						}
						return 0, ""
					}
				}
				client := &storeClient{"http://store", &http.Client{Transport: direct{s.handler(), when(tc.store)}}}
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				logger := slog.New(slog.DiscardHandler)
				var wg sync.WaitGroup
				for range processes {
					p := newPipeline(logger, newTestQueue(t, fake1), newTestQueue(t, fake2), client)
					wg.Go(func() { supervise(ctx, logger, p) })
				}
				for s.count() < events && time.Since(begin) < 2*time.Hour {
					time.Sleep(100 * time.Millisecond)
				}
				took := time.Since(begin)
				stop()
				wg.Wait()
				if err := s.check(want); err != nil {
					t.Error(err)
				}
				if took < tc.least || took > tc.most {
					t.Errorf("took %v", took)
				}
			})
		})
	}
}

// The example must not wait forever if an event is lost.
func TestWait(t *testing.T) {
	simulated(t, func(t *testing.T) {
		s := newStore()
		var saved atomic.Int64
		go func() {
			for _, id := range []string{"1", "2"} {
				time.Sleep(patience / 2)
				s.save(batch{Account: "a1", Events: []PricedEvent{{Event: Event{ID: id, Account: "a1"}}}})
				saved.Add(1)
			}
		}()
		if err := s.wait(t.Context(), 2); err != nil || saved.Load() != 2 {
			t.Errorf("got %v after %d events", err, saved.Load())
		}
		begin := time.Now()
		if err := s.wait(t.Context(), 3); err == nil || time.Since(begin) > patience+time.Second {
			t.Errorf("got %v after %v", err, time.Since(begin))
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := s.wait(ctx, 3); !errors.Is(err, context.Canceled) {
			t.Errorf("got %v", err)
		}
	})
}

func TestCheck(t *testing.T) {
	s := newStore()
	e := PricedEvent{Event{ID: "1", Account: "a1", Units: 3}, 6}
	s.save(batch{"a1", []PricedEvent{e, e}})
	s.save(batch{"a1", []PricedEvent{e}})
	if err := s.check(totals{events: 1, units: 3}); err != nil {
		t.Error(err)
	}
	if err := s.check(totals{events: 2, units: 3}); err == nil {
		t.Error("a lost event is not noticed")
	}
	s.accounts["a1"].amount++
	if err := s.check(totals{events: 1, units: 3}); err == nil {
		t.Error("a wrong total is not noticed")
	}
}
