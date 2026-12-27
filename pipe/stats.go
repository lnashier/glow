package pipe

import (
	"sync"
	"time"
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

	Idle    time.Duration // waiting for input, or for the run to end
	Busy    time.Duration // in the function of the step; for Read, this includes waiting for the input
	Waiting time.Duration // waiting for a retry delay or a rate limit
	Blocked time.Duration // waiting for the next step to take an item
}

// Stats reports what each step has done, in the order the steps were added.
// It is safe to call at any time, also while the pipeline is running. Values never go down.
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

	in, out, retries, failed int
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

func (m *meter) retried() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retries++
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
	m.out += n
	m.emitting++
	if m.now == busy {
		m.switchTo(blocked)
	}
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.emitting--
		if m.emitting == 0 && m.now == blocked {
			m.switchTo(busy)
		}
	}()
	send()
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
	s.Idle += m.times[idle]
	s.Busy += m.times[busy]
	s.Waiting += m.times[waiting]
	s.Blocked += m.times[blocked]
}

// metered returns an emit that is measured.
func metered[T any](m *meter, emit Emit[T]) Emit[T] {
	if m == nil {
		return emit
	}
	return func(data T) (ok bool) {
		m.emit(1, func() { ok = emit(data) })
		return ok && !m.unneeded()
	}
}
