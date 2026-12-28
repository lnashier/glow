package glow

import (
	"context"
	"errors"
	"sync"
	"time"
)

// session tracks one run of the network.
type session struct {
	// mu is held for as long as the network is running, so the network can't be changed meanwhile.
	mu sync.RWMutex

	// state guards the fields below. It is held only briefly.
	state       sync.Mutex
	uptime      uptime
	run         *run // nil unless the Network is running
	started     bool // set once the Network has been started
	stopPending bool // set when the Network is stopped before it is started
}

// run holds the signals that end a running network.
type run struct {
	// ctx ends all nodes right away.
	ctx    context.Context
	cancel context.CancelFunc
	// seedCtx ends only the seed nodes, so that data already in the network can be processed.
	seedCtx    context.Context
	seedCancel context.CancelFunc
	// stopped is set when Network.Stop has ended the run.
	stopped bool
	// looped has the nodes that may receive their own data again.
	looped map[*Node]bool
	// graceExceeded is set when the grace period has run out.
	graceExceeded bool
}

// errCutShort is returned by a node when its function was ended by the context of the run.
var errCutShort = errors.New("run is cut short")

// change must be called before the network is changed, and changed after that.
// It returns an error if the network is running. Waiting instead would block forever when a node function changes
// its own network.
func (s *session) change() error {
	if !s.mu.TryRLock() {
		return ErrNetworkRunning
	}
	return nil
}

func (s *session) changed() {
	s.mu.RUnlock()
}

// begin returns nil if the network was stopped before it was started.
func (s *session) begin(ctx context.Context) *run {
	s.state.Lock()
	defer s.state.Unlock()

	s.started = true
	if s.stopPending {
		s.stopPending = false
		return nil
	}

	r := &run{}
	r.ctx, r.cancel = context.WithCancel(ctx)
	r.seedCtx, r.seedCancel = context.WithCancel(r.ctx)
	s.run = r
	s.uptime.begin()
	return r
}

// end releases the run and reports whether Network.Stop has ended it, and whether its grace period has run out.
func (s *session) end(r *run) (stopped, graceExceeded bool) {
	s.state.Lock()
	defer s.state.Unlock()

	r.cancel()
	s.run = nil
	s.uptime.end()
	return r.stopped, r.graceExceeded
}

// stop tells the current run to end within the grace period. It returns nil if there is nothing to wait for.
func (s *session) stop(grace time.Duration) *run {
	s.state.Lock()
	defer s.state.Unlock()

	r := s.run
	if r == nil {
		if !s.started {
			s.stopPending = true
		}
		return nil
	}
	s.stopLocked(r, grace)
	return r
}

// stopRun is like stop, but does nothing if r has already ended.
func (s *session) stopRun(r *run, grace time.Duration) {
	s.state.Lock()
	defer s.state.Unlock()

	if s.run == r {
		s.stopLocked(r, grace)
	}
}

// stopLocked ends the run within the grace period. The caller must hold the state lock.
func (s *session) stopLocked(r *run, grace time.Duration) {
	if r.stopped || r.ctx.Err() != nil {
		// already ending
		return
	}

	r.stopped = true
	if grace > 0 {
		r.seedCancel()
		timer := time.AfterFunc(grace, func() {
			s.state.Lock()
			defer s.state.Unlock()
			if r.ctx.Err() == nil {
				r.graceExceeded = true
				r.cancel()
			}
		})
		context.AfterFunc(r.ctx, func() {
			timer.Stop()
		})
	} else {
		r.cancel()
	}
}

func (s *session) duration() time.Duration {
	s.state.Lock()
	defer s.state.Unlock()
	return s.uptime.duration()
}

// uptime is the time between start and stop, or until now if stop is not set.
type uptime struct {
	start time.Time
	stop  time.Time
}

func (u *uptime) begin() {
	u.start = time.Now()
	u.stop = time.Time{}
}

func (u *uptime) end() {
	u.stop = time.Now()
}

func (u *uptime) duration() time.Duration {
	if u.start.IsZero() {
		return 0
	}
	if u.stop.IsZero() {
		return time.Since(u.start)
	}
	return u.stop.Sub(u.start)
}
