// Package queueserver offers queues to other processes over HTTP. It is for tests and examples, where it stands for a hosted
// queue. It has no access control, and it is not made for large messages or many clients.
package queueserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

const (
	maxLeases = 10                     // messages for one request
	pollWait  = 500 * time.Millisecond // how long a request waits for the first message
)

// Server is a handler for one queue. A message is leased to a client for a while, and delivered again unless the client extends
// the lease, or tells what has become of the message.
type Server struct {
	queue pipe.Queue
	lease time.Duration
	mux   *http.ServeMux
	out   chan pipe.Delivery[pipe.Message]
	stop  context.CancelFunc
	done  chan error

	mu     sync.Mutex
	leases map[string]*lease
	closed bool
}

type lease struct {
	delivery pipe.Delivery[pipe.Message]
	expire   *time.Timer
}

// These are the bodies of requests and responses.
type (
	leased struct {
		Receipt string
		Attempt int
		Message pipe.Message
	}
	settlement struct {
		Receipt   string
		After     time.Duration
		Uncounted bool
	}
)

// New starts to serve a queue. Leases end after the given time.
func New(queue pipe.Queue, d time.Duration) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		queue:  queue,
		lease:  d,
		mux:    http.NewServeMux(),
		out:    make(chan pipe.Delivery[pipe.Message]),
		stop:   cancel,
		done:   make(chan error, 1),
		leases: make(map[string]*lease),
	}
	s.mux.HandleFunc("POST /publish", s.publish)
	s.mux.HandleFunc("POST /lease", s.take)
	s.mux.HandleFunc("POST /extend", s.extend)
	s.mux.HandleFunc("POST /ack", s.ack)
	s.mux.HandleFunc("POST /release", s.release)
	go func() {
		s.done <- queue.Receive(ctx, func(d pipe.Delivery[pipe.Message]) bool {
			select {
			case s.out <- d:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	return s
}

// ServeHTTP answers a request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Close ends all leases. Close the queue after that.
func (s *Server) Close() error {
	s.stop()
	err := <-s.done
	s.mu.Lock()
	s.closed = true
	all := s.leases
	s.leases = nil
	s.mu.Unlock()
	for _, l := range all {
		l.expire.Stop()
		err = errors.Join(err, l.delivery.Release(context.Background(), pipe.Redelivery{Uncounted: true}))
	}
	return err
}

func (s *Server) publish(w http.ResponseWriter, r *http.Request) {
	var messages []pipe.Message
	if !read(w, r, &messages) {
		return
	}
	// The client may be gone, but it is better to finish what was begun
	switch err := s.queue.Publish(context.WithoutCancel(r.Context()), messages...); {
	case errors.Is(err, pipe.ErrQueueFull):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// take leases messages to the client.
func (s *Server) take(w http.ResponseWriter, r *http.Request) {
	all := []leased{}
	timeout := time.NewTimer(pollWait)
	defer timeout.Stop()
	select {
	case d := <-s.out:
		all = s.add(all, d)
	case <-timeout.C:
	case <-r.Context().Done():
	}
	// Take others that are there already
	for more := len(all) > 0; more && len(all) < maxLeases; {
		select {
		case d := <-s.out:
			all = s.add(all, d)
		case <-time.After(time.Millisecond):
			more = false
		}
	}
	if r.Context().Err() != nil {
		// Nobody gets the answer, so don't wait for the leases to end
		for _, l := range all {
			s.settle(l.Receipt, func(d pipe.Delivery[pipe.Message]) error {
				return d.Release(context.Background(), pipe.Redelivery{Uncounted: true})
			})
		}
		return
	}
	_ = json.NewEncoder(w).Encode(all)
}

func (s *Server) add(all []leased, d pipe.Delivery[pipe.Message]) []leased {
	receipt := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = d.Release(context.Background(), pipe.Redelivery{Uncounted: true})
		return all
	}
	s.leases[receipt] = &lease{d, time.AfterFunc(s.lease, func() {
		s.settle(receipt, func(d pipe.Delivery[pipe.Message]) error {
			return d.Release(context.Background(), pipe.Redelivery{})
		})
	})}
	return append(all, leased{receipt, d.Attempt, d.Item})
}

var errNoLease = errors.New("lease has ended")

// settle ends a lease.
func (s *Server) settle(receipt string, f func(pipe.Delivery[pipe.Message]) error) error {
	s.mu.Lock()
	l, ok := s.leases[receipt]
	delete(s.leases, receipt)
	s.mu.Unlock()
	if !ok {
		return errNoLease
	}
	l.expire.Stop()
	return f(l.delivery)
}

func (s *Server) extend(w http.ResponseWriter, r *http.Request) {
	var b settlement
	if !read(w, r, &b) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.leases[b.Receipt]
	if !ok || !l.expire.Reset(s.lease) {
		answer(w, errNoLease)
	}
}

func (s *Server) ack(w http.ResponseWriter, r *http.Request) {
	var b settlement
	if read(w, r, &b) {
		answer(w, s.settle(b.Receipt, func(d pipe.Delivery[pipe.Message]) error {
			return d.Ack(context.WithoutCancel(r.Context()))
		}))
	}
}

func (s *Server) release(w http.ResponseWriter, r *http.Request) {
	var b settlement
	if read(w, r, &b) {
		answer(w, s.settle(b.Receipt, func(d pipe.Delivery[pipe.Message]) error {
			return d.Release(context.WithoutCancel(r.Context()), pipe.Redelivery{After: b.After, Uncounted: b.Uncounted})
		}))
	}
}

func read(w http.ResponseWriter, r *http.Request, body any) bool {
	if err := json.NewDecoder(r.Body).Decode(body); err != nil {
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return false
	}
	return true
}

func answer(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errNoLease):
		http.Error(w, err.Error(), http.StatusGone)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
