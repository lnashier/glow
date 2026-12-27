package glow

import (
	"context"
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

// end releases the run and reports whether Network.Stop has ended it.
func (s *session) end(r *run) bool {
	s.state.Lock()
	defer s.state.Unlock()

	r.cancel()
	s.run = nil
	s.uptime.end()
	return r.stopped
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
	r.stop(grace)
	return r
}

// stopRun is like stop, but does nothing if r has already ended.
func (s *session) stopRun(r *run, grace time.Duration) {
	s.state.Lock()
	defer s.state.Unlock()

	if s.run == r {
		r.stop(grace)
	}
}

// stop ends the run within the grace period. The caller must hold the state lock of the session.
func (r *run) stop(grace time.Duration) {
	if r.stopped || r.ctx.Err() != nil {
		// already ending
		return
	}

	r.stopped = true
	if grace > 0 {
		r.seedCancel()
		timer := time.AfterFunc(grace, r.cancel)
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
