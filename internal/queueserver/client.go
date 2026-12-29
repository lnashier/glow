package queueserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

// Client is a queue in another process. It connects when it is used.
type Client struct {
	url   string
	id    string // tells the clients apart
	lease time.Duration
	http  *http.Client
}

var _ pipe.KeyedQueue = (*Client)(nil)

// NewClient returns a client for the [Server] at the URL. Both must use the same time for a lease.
func NewClient(url string, lease time.Duration) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 100 // there are many calls at the same time
	return &Client{url, rand.Text(), lease, &http.Client{Transport: transport}}
}

// Publish stores messages. See [pipe.Queue].
func (c *Client) Publish(ctx context.Context, messages ...pipe.Message) error {
	return c.call(ctx, "publish", messages, nil)
}

// Receive delivers messages until ctx is done. See [pipe.Source].
func (c *Client) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	for {
		var leases []leased
		err := c.call(ctx, "lease", request{c.id}, &leases)
		if ctx.Err() != nil {
			err = nil
		}
		if err != nil {
			return err
		}
		all := make([]*held, len(leases))
		for i, l := range leases {
			all[i] = c.hold(l.Receipt)
		}
		for i, l := range leases {
			if !emit(pipe.Delivery[pipe.Message]{Item: l.Message, ID: l.Message.ID, Attempt: l.Attempt, Ack: all[i].ack, Release: all[i].release, Context: all[i].taken}) {
				for _, h := range all[i:] {
					_ = h.release(context.WithoutCancel(ctx), pipe.Redelivery{Uncounted: true})
				}
				return nil
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// KeepsKeys returns true. See [pipe.KeyedQueue].
func (c *Client) KeepsKeys() bool {
	return true
}

// held is a message in progress. Its lease is extended until it is settled.
type held struct {
	client  *Client
	receipt string
	taken   context.Context // done when the lease has ended
	stop    context.CancelFunc
	stopped sync.WaitGroup
}

func (c *Client) hold(receipt string) *held {
	ctx, cancel := context.WithCancel(context.Background())
	taken, lose := context.WithCancel(context.Background())
	h := &held{client: c, receipt: receipt, taken: taken, stop: cancel}
	h.stopped.Go(func() {
		defer lose()
		until := time.Now().Add(c.lease)
		ticker := time.NewTicker(c.lease / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				begin := time.Now()
				err := c.call(ctx, "extend", settlement{Receipt: receipt}, nil)
				switch {
				case err == nil:
					until = begin.Add(c.lease)
				case errors.Is(err, errNoLease) || time.Now().After(until):
					return
				}
			}
		}
	})
	return h
}

func (h *held) ack(ctx context.Context) error {
	defer h.stopped.Wait()
	defer h.stop()
	return h.client.call(ctx, "ack", settlement{Receipt: h.receipt}, nil)
}

func (h *held) release(ctx context.Context, r pipe.Redelivery) error {
	h.stop()
	h.stopped.Wait()
	return h.client.call(ctx, "release", settlement{h.receipt, r.After, r.Uncounted}, nil)
}

func (c *Client) call(ctx context.Context, what string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/"+what, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		err := fmt.Errorf("%s: %s: %s", what, resp.Status, bytes.TrimSpace(text))
		switch resp.StatusCode {
		case http.StatusInsufficientStorage:
			err = fmt.Errorf("%w: %w", pipe.ErrQueueFull, err)
		case http.StatusGone:
			err = fmt.Errorf("%w: %w", errNoLease, err)
		}
		return err
	}
	if out == nil {
		// Read everything, so that the connection can be used again
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
