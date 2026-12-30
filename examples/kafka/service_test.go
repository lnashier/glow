package main

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// unreliable is a connection to the store that can fail.
type unreliable struct {
	http.RoundTripper
	fails func() bool
}

func (u unreliable) RoundTrip(r *http.Request) (*http.Response, error) {
	if u.fails() {
		return nil, errors.New("connection refused")
	}
	resp, err := u.RoundTripper.RoundTrip(r)
	if err == nil && u.fails() {
		_ = resp.Body.Close()
		return nil, errors.New("connection reset") // it is done, but nobody knows
	}
	return resp, err
}

// Three copies of the service work while something is wrong. Every event has to be counted once, and healthy ones must not be rejected.
func TestService(t *testing.T) {
	t.Parallel()
	const outage = 3 * testSession
	for name, tc := range map[string]struct {
		flaky, storeDown, cut bool
		least, most           time.Duration
	}{
		"nothing is wrong":        {most: 90 * time.Second},
		"calls fail now and then": {flaky: true, most: 90 * time.Second},
		"store is down":           {storeDown: true, least: outage, most: outage + 90*time.Second},
		"Kafka is down":           {cut: true, least: outage, most: outage + 90*time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const events = 3000
			brokers, _ := startServer(t)
			_, incoming := newTopic(t, brokers, partitions)
			_, priced := newTopic(t, brokers, partitions)
			s := newStore()
			server := httptest.NewServer(s.handler())
			defer server.Close()
			var down, cut atomic.Bool
			client := newStoreClient(server.URL)
			client.http.Transport = unreliable{client.http.Transport, func() bool {
				return down.Load() || tc.flaky && rand.IntN(20) == 0
			}}
			dialer := kgo.Dialer(func(ctx context.Context, network, address string) (net.Conn, error) {
				if cut.Load() {
					return nil, errors.New("connection refused")
				}
				c, err := new(net.Dialer).DialContext(ctx, network, address)
				return &badConn{Conn: c, cut: &cut}, err
			})

			want, err := publish(t.Context(), incoming(), 0, events)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			logger := slog.New(slog.DiscardHandler)
			var copies sync.WaitGroup
			for range processes {
				p := newPipeline(logger, incoming(dialer), priced(dialer), client, mostDelay)
				copies.Go(func() { supervise(ctx, logger, p) })
			}
			begin := time.Now()
			if tc.storeDown || tc.cut {
				until(t, "the first events are done", func() bool { return s.count() > 0 })
				down.Store(tc.storeDown)
				cut.Store(tc.cut)
				if n := s.count(); n > events/2 {
					t.Errorf("%d events were done before the outage", n)
				}
				time.Sleep(outage)
				down.Store(false)
				cut.Store(false)
			}
			for s.count() < events && time.Since(begin) < tc.most {
				time.Sleep(10 * time.Millisecond)
			}
			took := time.Since(begin)
			stop()
			copies.Wait()
			if err := s.check(want); err != nil {
				t.Error(err)
			}
			if took < tc.least || took > tc.most {
				t.Errorf("took %v", took)
			}
		})
	}
}

// Nobody can look up a price for a long time, so each event is delivered more often than maxDeliveries allows. An outage is not the fault
// of the events, so none of them may be rejected.
func TestLongOutage(t *testing.T) {
	t.Parallel()
	const events = 20
	brokers, _ := startServer(t)
	_, incoming := newTopic(t, brokers, partitions)
	_, priced := newTopic(t, brokers, partitions)
	s := newStore()
	server := httptest.NewServer(s.handler())
	defer server.Close()
	var down atomic.Bool
	down.Store(true)
	client := newStoreClient(server.URL)
	client.http.Transport = unreliable{client.http.Transport, down.Load}

	want, err := publish(t.Context(), incoming(), 0, events)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	logger := slog.New(slog.DiscardHandler)
	p := newPipeline(logger, incoming(), priced(), client, 100*time.Millisecond) // short, so that there are many deliveries
	var running sync.WaitGroup
	running.Go(func() { supervise(ctx, logger, p) })

	// The number of times that events were given back, because there was no price
	givenBack := func() int {
		for _, stats := range p.Stats() {
			if stats.Step == "unpriced" {
				return stats.In
			}
		}
		return 0
	}
	for end := time.Now().Add(time.Minute); givenBack() < 3*maxDeliveries*events/2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("events were given back only %d times", givenBack())
		}
	}
	down.Store(false)
	until(t, "all events are done", func() bool { return s.count() >= events })
	stop()
	running.Wait()
	if err := s.check(want); err != nil {
		t.Error(err)
	}
}

// The example must not wait forever if an event is lost.
func TestWait(t *testing.T) {
	s := newStore()
	s.patience = 200 * time.Millisecond
	go func() {
		for _, id := range []string{"1", "2"} {
			time.Sleep(s.patience / 2)
			s.save(batch{Account: "a1", Events: []PricedEvent{{Event: Event{ID: id, Account: "a1"}}}})
		}
	}()
	if err := s.wait(t.Context(), 2); err != nil {
		t.Error(err)
	}
	if err := s.wait(t.Context(), 3); err == nil {
		t.Error("a lost event is not noticed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.wait(ctx, 3); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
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
