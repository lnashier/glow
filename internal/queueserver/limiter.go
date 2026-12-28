package queueserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

// LimitServer is a handler for a limit of n calls in any period.
type LimitServer struct {
	n   int
	per time.Duration

	mu    sync.Mutex
	calls []time.Time // up to n of them, the oldest one first
	down  bool
}

// NewLimitServer returns a handler for a new limit.
func NewLimitServer(n int, per time.Duration) *LimitServer {
	return &LimitServer{n: n, per: per}
}

// SetDown makes the server fail, or work again.
func (s *LimitServer) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// ServeHTTP counts a call if it may start now. It answers with the time to wait before the client asks again, or zero.
func (s *LimitServer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		http.Error(w, "limiter is down", http.StatusServiceUnavailable)
		return
	}
	var wait time.Duration
	now := time.Now()
	if len(s.calls) == s.n {
		wait = max(0, s.calls[0].Add(s.per).Sub(now))
	}
	if wait == 0 {
		s.calls = append(s.calls, now)
		s.calls = s.calls[max(0, len(s.calls)-s.n):]
	}
	_ = json.NewEncoder(w).Encode(wait)
}

// LimitClient is a limiter in another process.
type LimitClient struct {
	url string
}

var _ pipe.Limiter = (*LimitClient)(nil)

// NewLimitClient returns a client for the [LimitServer] at the URL.
func NewLimitClient(url string) *LimitClient {
	return &LimitClient{url}
}

// Wait returns when the call may start. See [pipe.Limiter].
func (c *LimitClient) Wait(ctx context.Context) error {
	for {
		d, err := c.ask(ctx)
		if err != nil || d == 0 {
			return err
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *LimitClient) ask(ctx context.Context) (d time.Duration, err error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("limiter: %s", resp.Status)
	}
	err = json.NewDecoder(resp.Body).Decode(&d)
	return d, err
}
