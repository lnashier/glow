package pipe

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lnashier/glow"
)

// StepStats reports what a step has done. Values are totals for all replicas and all runs.
//
// A replica is always idle, busy, waiting or blocked while the pipeline runs. The step that is mostly busy or waiting is the
// slow one. Steps before it are mostly blocked, and steps after it are mostly idle.
type StepStats struct {
	Step     string // key of the step, see [Key]
	Replicas int

	In      int // items received
	Out     int // items emitted
	Retries int // calls repeated after an error, see [Retry]
	Failed  int // items that still failed after all the retries
	// AckFailed counts calls of Ack and Release that have returned an error, see [Consume]. The source delivers these items
	// again.
	AckFailed int
	// Lost counts items that the source has taken back before they were done, see [Delivery]. If that happens often, the
	// timeout of the queue is too short, or the items take too long.
	Lost int
	// LimiterFailed counts errors of the [Limiter], see [RateLimiter]. The step waits and asks again.
	LimiterFailed int
	Late          int // items dropped because they were emitted after the function had returned, see [Emit]

	Idle    time.Duration // waiting for input, or for the run to end
	Busy    time.Duration // in the function of the step; for Read, this includes waiting for the input
	Waiting time.Duration // waiting for a retry delay or a rate limit
	Blocked time.Duration // waiting for the next step to take an item

	// These are for [Consume], and tell how it is now. They are zero when the pipeline is not running.
	InFlight int           // items accepted, but not acknowledged or released yet
	Oldest   time.Duration // how long the oldest of them has been in progress
}

// Stats reports what each step has done, in the order the steps were added.
// It is safe to call at any time, also while the pipeline is running. Values never go down,
// except InFlight and Oldest.
func (p *Pipeline) Stats() []StepStats {
	p.mu.Lock()
	defer p.mu.Unlock()

	all := make([]StepStats, 0, p.count)
	for _, s := range p.steps {
		if s.part {
			continue
		}
		stats := StepStats{Step: s.key, Replicas: s.replicas}
		for _, m := range s.meters {
			m.addTo(&stats)
		}
		stats.AckFailed = int(s.ackFailed.Load())
		stats.Lost = int(s.lost.Load())
		if in := s.intake.Load(); in != nil {
			stats.InFlight, stats.Oldest = in.progress()
		}
		all = append(all, stats)
	}
	return all
}

// activity is what a node is doing.
type activity int

const (
	off activity = iota // not running
	idle
	busy
	waiting
	blocked
	activities // number of the above
)

// meter measures one node. A nil meter does nothing.
type meter struct {
	step *step

	mu       sync.Mutex // held only briefly
	now      activity
	since    time.Duration
	times    [activities]time.Duration
	emitting int // number of emits in progress, the function can emit from more than one goroutine

	run     *run
	drained chan struct{} // closed when no emit is in progress anymore, nil unless a call waits for that

	in, out, retries, failed, late, limiterFailed int
}

// epoch is where the clock starts. Only the difference between two readings matters.
var epoch = time.Now()

// clock is faster than time.Now, because it doesn't read the wall clock.
func clock() time.Duration {
	return time.Since(epoch)
}

// switchTo records the time of the current activity and starts a new one. The caller must hold the lock.
func (m *meter) switchTo(a activity) {
	t := clock()
	m.times[m.now] += t - m.since
	m.now, m.since = a, t
}

// set changes what the node is doing.
func (m *meter) set(a activity) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.switchTo(a)
}

// received counts an item. The node is busy with it from now on.
func (m *meter) received() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.in++
	m.switchTo(busy)
}

// count is like received, for a node that does several things at the same time.
func (m *meter) count() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.in++
}

func (m *meter) retried() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retries++
}

func (m *meter) limiterHasFailed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.limiterFailed++
}

func (m *meter) gaveUp() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failed++
}

// emit calls send and counts n items. The node is blocked as long as any emit is in progress.
func (m *meter) emit(n int, send func()) {
	if m == nil {
		send()
		return
	}
	m.mu.Lock()
	m.emitBegin(n)
	m.mu.Unlock()

	defer m.emitEnd()
	send()
}

// emitBegin counts an emit in progress. The caller must hold the lock.
func (m *meter) emitBegin(n int) {
	m.out += n
	m.emitting++
	if m.now == busy {
		m.switchTo(blocked)
	}
}

func (m *meter) emitEnd() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.emitting--
	if m.emitting > 0 {
		return
	}
	if m.now == blocked {
		m.switchTo(busy)
	}
	if m.drained != nil {
		close(m.drained)
		m.drained = nil
	}
}

// call is one call of a function that can emit. The meter guards it.
type call struct {
	run      *run
	returned bool
	failed   bool // set if it has returned an error
	cut      bool // set if it was cut short because the run was ending
	refuses  bool // set if the function is told that a late item was not accepted, so that nothing is lost
}

// begin is called before each call of a function that can emit.
func (m *meter) begin() *call {
	return &call{run: m.runNow()}
}

// start prepares the meter for a new run.
func (m *meter) start(r *run) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.run = r
}

func (m *meter) runNow() *run {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.run
}

// end is called after the call has returned err. What the function emits from then on is late.
//
// It waits for emits in progress, which come from goroutines that the function didn't wait for. They were in time, so the
// data must not be lost. If the call has failed, the data doesn't matter.
func (m *meter) end(ctx context.Context, c *call, err error) {
	m.mu.Lock()
	c.returned = true
	c.failed = err != nil
	c.cut = ctx.Err() != nil || m.unneeded()
	var drained chan struct{}
	if m.emitting > 0 && (err == nil || errors.Is(err, glow.ErrNodeGoingAway)) {
		drained = make(chan struct{})
		m.drained = drained
	}
	m.mu.Unlock()

	if drained != nil {
		<-drained
	}
}

// inTime reports whether the call is still running, and counts a late item otherwise. The caller must hold the lock.
func (m *meter) inTime(c *call) bool {
	if !c.returned {
		return true
	}
	// It is normal to drop data when the run is ending or nobody needs it
	if c.cut || c.refuses || m.unneeded() {
		return false
	}
	m.late++
	if m.step.tracked && !c.failed && c.run == m.run {
		m.run.fail(&glow.NodeError{Node: m.step.key, Err: ErrLateEmit})
	}
	return false
}

// emitFrom is like emit for one item of a call. It returns false if the item is late, and doesn't send it.
func (m *meter) emitFrom(c *call, send func()) bool {
	m.mu.Lock()
	if !m.inTime(c) {
		m.mu.Unlock()
		return false
	}
	m.emitBegin(1)
	m.mu.Unlock()

	defer m.emitEnd()
	send()
	return true
}

// keepFrom calls keep, which must be fast, unless the item is late. Calls of keep don't overlap.
func (m *meter) keepFrom(c *call, keep func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.inTime(c) {
		return false
	}
	keep()
	return true
}

func (m *meter) addTo(s *StepStats) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Include what is still in progress
	m.switchTo(m.now)

	s.In += m.in
	s.Out += m.out
	s.Retries += m.retries
	s.Failed += m.failed
	s.Late += m.late
	s.LimiterFailed += m.limiterFailed
	s.Idle += m.times[idle]
	s.Busy += m.times[busy]
	s.Waiting += m.times[waiting]
	s.Blocked += m.times[blocked]
}

// sending calls f with an emit that is measured, and drops what f emits after it has returned.
func sending[T any](ctx context.Context, m *meter, emit Emit[T], f func(Emit[T]) error) error {
	call := m.begin()
	err := f(func(data T) (ok bool) {
		return m.emitFrom(call, func() { ok = emit(data) }) && ok && !m.unneeded()
	})
	m.end(ctx, call, err)
	return err
}

// metered returns an emit that is measured, for functions that never emit late.
func metered[T any](m *meter, emit Emit[T]) Emit[T] {
	if m == nil {
		return emit
	}
	return func(data T) (ok bool) {
		m.emit(1, func() { ok = emit(data) })
		return ok && !m.unneeded()
	}
}
