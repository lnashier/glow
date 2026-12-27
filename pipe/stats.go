package pipe

import (
	"sync"
	"time"
)

// StepStats tells what a step has done so far, all of its replicas together.
//
// While the Pipeline is running, each replica is either idle, busy, waiting or blocked. The step that is mostly busy or
// waiting is the one that slows the Pipeline down. Steps before it are mostly blocked, and steps after it are idle.
type StepStats struct {
	Step     string // key of the step, see [Key]
	Replicas int

	In      int // data points received
	Out     int // data points emitted
	Retries int // calls made again after an error, see [Retry]
	Failed  int // data points for which the function returned an error, after all the retries

	Idle    time.Duration // waiting for data, or for the other steps to finish
	Busy    time.Duration // in the function of the step, for Read it includes waiting for the input
	Waiting time.Duration // waiting for the delay of a retry, or for the rate limit
	Blocked time.Duration // waiting for the next steps to take the data
}

// Stats returns what each step has done so far, in the order the steps were added.
// It can be called at any time, also while the Pipeline is running. Values are kept between runs, so they only grow.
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

// activity is what a Node is doing.
type activity int

const (
	off activity = iota // not running
	idle
	busy
	waiting
	blocked
	activities // number of the above
)

// meter measures a single Node. A nil meter does nothing.
type meter struct {
	mu       sync.Mutex // held only briefly
	now      activity
	since    time.Duration
	times    [activities]time.Duration
	emitting int // number of emits in progress, the function can emit from more than one goroutine

	in, out, retries, failed int
}

// epoch is where the clock starts, only the difference between two readings matters.
var epoch = time.Now()

// clock is faster than time.Now, as it doesn't read the wall clock.
func clock() time.Duration {
	return time.Since(epoch)
}

// switchTo must be called with the lock held.
func (m *meter) switchTo(a activity) {
	t := clock()
	m.times[m.now] += t - m.since
	m.now, m.since = a, t
}

// set changes what the Node is doing now.
func (m *meter) set(a activity) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.switchTo(a)
}

// received counts a data point, the Node is busy with it from now on.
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

// emit counts n data points sent by the given function.
// The Node is blocked as long as any emit is in progress.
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

// metered returns emit that is measured.
func metered[T any](m *meter, emit Emit[T]) Emit[T] {
	if m == nil {
		return emit
	}
	return func(data T) (ok bool) {
		m.emit(1, func() { ok = emit(data) })
		return ok
	}
}
