package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

// store stands for a database that all the processes can reach. It is in the main process, and forgets everything when that ends.
type store struct {
	mu       sync.Mutex
	accounts map[string]*account
	events   map[string]PricedEvent
	rejected map[string]string // reasons
	batches  int
	repeated int // events that came again

	patience time.Duration // how long to wait for the next event
}

type account struct {
	price         int64 // of a unit
	units, amount int64 // totals of all the events
}

func newStore() *store {
	s := &store{accounts: make(map[string]*account), events: make(map[string]PricedEvent), rejected: make(map[string]string), patience: 30 * time.Second}
	for i := range accounts {
		s.accounts[accountName(i)] = &account{price: int64(1 + i%3)}
	}
	return s
}

// batch is what a process stores with one request.
type batch struct {
	Account string        `json:"account"`
	Events  []PricedEvent `json:"events"`
}

func (s *store) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /price/{account}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		a := s.accounts[r.PathValue("account")]
		if a == nil {
			http.Error(w, "no such account", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(a.price)
	})
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		var b batch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.save(b)
	})
	mux.HandleFunc("POST /rejected", func(w http.ResponseWriter, r *http.Request) {
		var b Rejected
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.rejected[b.ID] = b.Reason
	})
	return mux
}

// save stores the events of an account and adds them to its totals. An event can come more than once, so only the ones that are new are
// added.
func (s *store) save(b batch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batches++
	a := s.accounts[b.Account]
	for _, e := range b.Events {
		if _, ok := s.events[e.ID]; ok || a == nil {
			s.repeated++
			continue
		}
		s.events[e.ID] = e
		a.units += e.Units
		a.amount += e.Amount
	}
}

// count returns the number of events that are stored or rejected.
func (s *store) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events) + len(s.rejected)
}

// check compares what is stored with what was published.
func (s *store) check(want totals) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	got := totals{events: len(s.events), rejected: len(s.rejected)}
	sums := make(map[string]account)
	for _, e := range s.events {
		got.units += e.Units
		sum := sums[e.Account]
		sum.units += e.Units
		sum.amount += e.Units * s.accounts[e.Account].price
		sums[e.Account] = sum
	}
	wrong := 0
	for name, a := range s.accounts {
		if a.units != sums[name].units || a.amount != sums[name].amount {
			wrong++
		}
	}
	fmt.Printf("%d events are stored in %d batches, %d are rejected, %d came again\n", got.events, s.batches, got.rejected, s.repeated)
	if got != want || wrong > 0 {
		return fmt.Errorf("got %+v, want %+v, %d accounts have wrong totals", got, want, wrong)
	}
	return nil
}

// storeClient is how a process uses the store.
type storeClient struct {
	url  string
	http *http.Client
}

// newStoreClient returns a client that keeps its connections. By default, only two are kept, and the others are made again for each call.
func newStoreClient(url string) *storeClient {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 32
	return &storeClient{url, &http.Client{Transport: t, Timeout: 10 * time.Second}}
}

var errNoAccount = errors.New("no such account")

func (c *storeClient) price(ctx context.Context, account string) (price int64, err error) {
	err = c.call(ctx, http.MethodGet, "/price/"+account, nil, &price)
	return price, err
}

func (c *storeClient) save(ctx context.Context, b pipe.KeyBatch[string, PricedEvent]) error {
	return c.call(ctx, http.MethodPost, "/events", batch{b.Key, b.Items}, nil)
}

func (c *storeClient) reject(ctx context.Context, r Rejected) error {
	return c.call(ctx, http.MethodPost, "/rejected", r, nil)
}

func (c *storeClient) call(ctx context.Context, method, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, method, c.url+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errNoAccount
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("store: %s", resp.Status)
	case out != nil:
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, err = io.Copy(io.Discard, resp.Body) // so that the connection can be used again
	return err
}
