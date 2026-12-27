package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/lnashier/glow/pipe"
)

type customer struct {
	Name string `json:"name"`
	Tier string `json:"tier"`
}

// customerAPI is a client of a local server that behaves like a busy one.
type customerAPI struct {
	*httptest.Server
}

func newCustomerAPI() *customerAPI {
	customers := map[string]customer{
		"c1": {"Ada", "gold"},
		"c2": {"Grace", "silver"},
		"c3": {"Alan", "gold"},
		"c4": {"Edsger", "bronze"},
		"c5": {"Barbara", "silver"},
	}
	const limit = 5
	busy := make(chan struct{}, limit)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /customers/{id}", func(w http.ResponseWriter, r *http.Request) {
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		time.Sleep(5 * time.Millisecond)

		id := r.PathValue("id")
		if id == "c500" || rand.IntN(5) == 0 {
			http.Error(w, "something went wrong", http.StatusInternalServerError)
			return
		}
		c, ok := customers[id]
		if !ok {
			http.Error(w, "no such customer", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(c)
	})
	return &customerAPI{httptest.NewServer(mux)}
}

func (a *customerAPI) enrich(ctx context.Context, o Order, emit pipe.Emit[EnrichedOrder]) error {
	// Limit for a single attempt
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL+"/customers/"+url.PathEscape(o.Customer), nil)
	if err != nil {
		return pipe.Permanent(err)
	}
	resp, err := a.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		// Asking again will not help
		return pipe.Permanent(fmt.Errorf("unknown customer %s", o.Customer))
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("customer API: %s", resp.Status)
	}
	var c customer
	if err = json.NewDecoder(resp.Body).Decode(&c); err != nil {
		return err
	}
	emit(EnrichedOrder{Order: o, Name: c.Name, Tier: c.Tier})
	return nil
}
