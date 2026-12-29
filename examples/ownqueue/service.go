package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

// Service stands for a hosted queue, so that there is nothing to install. In a real program, this is the client library of the
// service.
type Service struct {
	mu       sync.Mutex
	messages []*stored
}

type stored struct {
	message    pipe.Message
	deliveries int
	hidden     time.Time // until then, nobody else gets it
	receipt    string    // of the last delivery
}

// Lease is a message that belongs to the caller for a while.
type Lease struct {
	Message    pipe.Message
	Receipt    string
	Deliveries int
}

var (
	errTooMany  = errors.New("too many messages at once")
	errTooLarge = errors.New("message is too large")
	errReceipt  = errors.New("receipt is not valid anymore")
)

// Send stores messages. It returns an error for each of them, which is nil if the message is stored, or one for the whole call.
func (s *Service) Send(ctx context.Context, messages []pipe.Message) ([]error, error) {
	if len(messages) > maxBatch {
		return nil, errTooMany
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make([]error, len(messages))
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range messages {
		if len(m.Body) > maxSize {
			results[i] = errTooLarge
			continue
		}
		if m.ID == "" {
			m.ID = rand.Text()
		}
		s.messages = append(s.messages, &stored{message: clone(m)})
	}
	return results, nil
}

// Lease returns up to n messages, and hides them for the time d. If there are none, it waits for a while.
func (s *Service) Lease(ctx context.Context, n int, d time.Duration) ([]Lease, error) {
	for range 100 {
		if all := s.lease(n, d); len(all) > 0 {
			return all, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil, nil
}

func (s *Service) lease(n int, d time.Duration) []Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var all []Lease
	for _, m := range s.messages {
		if len(all) == n {
			break
		}
		if now.Before(m.hidden) {
			continue
		}
		m.deliveries++
		m.hidden = now.Add(d)
		m.receipt = rand.Text()
		all = append(all, Lease{Message: clone(m.message), Receipt: m.receipt, Deliveries: m.deliveries})
	}
	return all
}

// Extend hides a message for the time d from now.
func (s *Service) Extend(_ context.Context, receipt string, d time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.messages {
		if m.receipt == receipt {
			m.hidden = time.Now().Add(d)
			return nil
		}
	}
	return errReceipt
}

// Delete removes a message.
func (s *Service) Delete(_ context.Context, receipt string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.messages {
		if m.receipt == receipt {
			s.messages = append(s.messages[:i], s.messages[i+1:]...)
			return nil
		}
	}
	return errReceipt
}

// Len returns the number of messages.
func (s *Service) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

func clone(m pipe.Message) pipe.Message {
	m.Body = bytes.Clone(m.Body)
	m.Headers = maps.Clone(m.Headers)
	return m
}
