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
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

const (
	maxLeases = 10                     // messages for one request
	maxParked = 1000                   // messages that wait for their key
	pollWait  = 500 * time.Millisecond // how long a request waits for the first message
)

// Server is a handler for one queue. A message is leased to a client for a while, and delivered again unless the client extends
// the lease, or tells what has become of the message. While a client has a message with a key, the others get none with that key.
type Server struct {
	queue pipe.Queue
	lease time.Duration
	mux   *http.ServeMux
	out   chan pipe.Delivery[pipe.Message]
	stop  context.CancelFunc
	done  chan error

	mu     sync.Mutex
	leases map[string]*lease
	owners map[string]*owner             // of the keys in progress
	parked []pipe.Delivery[pipe.Message] // these can't be leased to the client that was there, because of their key
	freed  chan struct{}                 // closed when a key has no owner anymore
	closed bool
}

type lease struct {
	delivery pipe.Delivery[pipe.Message]
	expire   *time.Timer
}

// owner is the client that has all the messages with a key.
type owner struct {
	client string
	leases int
}

// These are the bodies of requests and responses.
type (
	leased struct {
		Receipt string
		Attempt int
		Message pipe.Message
	}
	request struct {
		Client string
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
		owners: make(map[string]*owner),
		freed:  make(chan struct{}),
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
	all, parked := s.leases, s.parked
	s.leases, s.parked = nil, nil
	s.mu.Unlock()
	for _, l := range all {
		l.expire.Stop()
		err = errors.Join(err, l.delivery.Release(context.Background(), pipe.Redelivery{Uncounted: true}))
	}
	for _, d := range parked {
		err = errors.Join(err, d.Release(context.Background(), pipe.Redelivery{Uncounted: true}))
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
	var b request
	if !read(w, r, &b) {
		return
	}
	all := []leased{}
	timeout := time.NewTimer(pollWait)
	defer timeout.Stop()
	for more := true; more && len(all) < maxLeases; {
		l, out, freed := s.unpark(b.Client)
		if l != nil {
			all = append(all, *l)
			continue
		}
		if len(all) > 0 {
			timeout.Reset(time.Millisecond) // take others that are there already
		}
		select {
		case d := <-out:
			if l := s.add(b.Client, d); l != nil {
				all = append(all, *l)
			}
		case <-freed:
		case <-timeout.C:
			more = false
		case <-r.Context().Done():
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

// unpark leases a parked message to the client. If there is none, it returns where to wait for messages.
func (s *Server) unpark(client string) (*leased, <-chan pipe.Delivery[pipe.Message], <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, d := range s.parked {
		if s.mayHave(client, d.Item.Key) {
			s.parked = slices.Delete(s.parked, i, i+1)
			return s.lend(client, d), nil, nil
		}
	}
	if len(s.parked) >= maxParked {
		return nil, nil, s.freed
	}
	return nil, s.out, s.freed
}

// add leases a message to the client. It parks the message and returns nil if another client has the key.
func (s *Server) add(client string, d pipe.Delivery[pipe.Message]) *leased {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = d.Release(context.Background(), pipe.Redelivery{Uncounted: true})
		return nil
	}
	if !s.mayHave(client, d.Item.Key) {
		s.parked = append(s.parked, d)
		return nil
	}
	return s.lend(client, d)
}

// lend starts a lease. The caller must hold the lock.
func (s *Server) lend(client string, d pipe.Delivery[pipe.Message]) *leased {
	if key := d.Item.Key; key != "" {
		if s.owners[key] == nil {
			s.owners[key] = &owner{client: client}
		}
		s.owners[key].leases++
	}
	receipt := rand.Text()
	s.leases[receipt] = &lease{d, time.AfterFunc(s.lease, func() {
		s.settle(receipt, func(d pipe.Delivery[pipe.Message]) error {
			return d.Release(context.Background(), pipe.Redelivery{})
		})
	})}
	return &leased{receipt, d.Attempt, d.Item}
}

// mayHave reports whether the client can get a message with the key. The caller must hold the lock.
func (s *Server) mayHave(client, key string) bool {
	o := s.owners[key]
	return o == nil || o.client == client
}

// disown ends one lease of the key. The caller must hold the lock.
func (s *Server) disown(key string) {
	o := s.owners[key]
	if o == nil {
		return
	}
	if o.leases--; o.leases == 0 {
		delete(s.owners, key)
		close(s.freed)
		s.freed = make(chan struct{})
	}
}

var errNoLease = errors.New("lease has ended")

// settle ends a lease.
func (s *Server) settle(receipt string, f func(pipe.Delivery[pipe.Message]) error) error {
	s.mu.Lock()
	l, ok := s.leases[receipt]
	delete(s.leases, receipt)
	if ok {
		s.disown(l.delivery.Item.Key)
	}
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
