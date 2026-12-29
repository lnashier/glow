package dashboard

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow"
)

// Monitor measures the nodes of a network that is not a pipeline, for a page like the one of [Handler].
//
//	m := dashboard.NewMonitor()
//	net := glow.New(m.Option())
//	// add nodes and links
//	mux.Handle("/network/", http.StripPrefix("/network", m.Handler("crawler")))
//
// It works for networks made with package typed too. For a pipeline, use [Handler], which knows more about it.
type Monitor struct {
	mu      sync.Mutex // held only briefly
	net     *glow.Network
	reused  bool
	nodes   map[string]*nodeMeter
	ended   time.Time // when a node has ended last
	tallies map[[2]string]*tally
	failure *failure // the last one
}

type failure struct {
	node string
	at   time.Time
}

// NewMonitor creates a monitor. It is for one network.
func NewMonitor() *Monitor {
	return &Monitor{nodes: make(map[string]*nodeMeter), tallies: make(map[[2]string]*tally)}
}

// Option returns the option for [glow.New]. The monitor measures what is inside of it, so put it before other middleware to
// include that.
func (m *Monitor) Option() glow.NetworkOpt {
	return func(n *glow.Network) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.net != nil && m.net != n {
			// Keys are unique only in one network, so the numbers would be mixed up. The page tells about it
			m.reused = true
			return
		}
		m.net = n
		glow.Middleware(m.measure)(n)
	}
}

// Handler returns the page of the network. The name is its title. See the function [Handler] for how to serve it.
func (m *Monitor) Handler(name string, opt ...Option) http.Handler {
	return handler(func(now time.Duration) stats { return m.read(name, now) }, opt)
}

// measure is the middleware. The network calls it when a node starts.
func (m *Monitor) measure(key string, next glow.NodeFunc) glow.NodeFunc {
	n := m.start(key)
	return func(ctx context.Context, data any, emit func(any)) error {
		l := n.laneOf(ctx, m)
		c := l.begin()
		err := next(ctx, data, func(d any) {
			if !c.emitBegin() {
				emit(d) // the function has returned already, so this is not a part of the call
				return
			}
			defer c.emitEnd()
			emit(d)
		})
		c.end()
		switch {
		case err == nil, errors.Is(err, glow.ErrSeedingDone):
		case errors.Is(err, glow.ErrNodeGoingAway):
			n.setState("left")
		case ctx.Err() == nil:
			n.setState("failed")
			m.mu.Lock()
			m.failure = &failure{key, time.Now()}
			m.mu.Unlock()
		}
		return err
	}
}

// nodeMeter measures one node, in all sessions together.
type nodeMeter struct {
	seed bool

	mu     sync.Mutex
	state  string // left, failed or done, empty while the node runs
	stream bool   // it reads the items itself, so nobody knows when it works
	begun  time.Time
	called bool             // set once the function was called in this session
	lanes  map[string]*lane // by the node that the items come from. The function runs once at a time for each of them
	fast   *sync.Map        // the same lanes by *glow.Link, of this session
}

// start prepares the meter for a session.
func (m *Monitor) start(key string) *nodeMeter {
	var from []string
	links := m.net.Ingress(key)
	for _, l := range links {
		if !l.Paused() {
			from = append(from, l.From())
		}
	}
	if len(links) == 0 {
		from = []string{""}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[key]
	if n == nil {
		n = &nodeMeter{lanes: make(map[string]*lane)}
		m.nodes[key] = n
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.begun.IsZero() && !n.called {
		// Nothing has told when the last session has ended for this node, but the other nodes know it
		n.stop(m.ended)
	}
	n.seed = len(links) == 0
	n.state, n.stream, n.called = "", false, false
	n.begun = time.Now()
	n.fast = new(sync.Map)
	for _, f := range from {
		n.lane(f).start(n.begun)
	}
	return n
}

// lane returns the lane, and creates it if there is none. The caller must hold the lock.
func (n *nodeMeter) lane(from string) *lane {
	l := n.lanes[from]
	if l == nil {
		l = &lane{}
		n.lanes[from] = l
	}
	return l
}

// laneOf returns the lane of the item that the function is called for.
func (n *nodeMeter) laneOf(ctx context.Context, m *Monitor) *lane {
	link, ok := glow.LinkOf(ctx)
	if l, found := n.fast.Load(link); found {
		return l.(*lane)
	}
	// It is the first item of the link in this session
	n.mu.Lock()
	defer n.mu.Unlock()
	from := ""
	if ok {
		from = link.From()
	}
	if !ok && !n.seed {
		n.stream = true
		for _, l := range n.lanes {
			l.stop(n.begun)
		}
	}
	l := n.lane(from)
	n.fast.Store(link, l)
	if !n.called {
		n.called = true
		fast := n.fast
		context.AfterFunc(ctx, func() { m.end(n, fast) })
	}
	return l
}

// end is called when the node has ended, or is told to. Calls in progress go on.
func (m *Monitor) end(n *nodeMeter, session *sync.Map) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if now.After(m.ended) {
		m.ended = now
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.fast != session {
		return // the next session has begun already
	}
	n.stop(now)
}

// stop ends all lanes. The caller must hold the lock.
func (n *nodeMeter) stop(at time.Time) {
	for _, l := range n.lanes {
		l.stop(at)
	}
	if n.state == "" {
		n.state = "done"
	}
}

func (n *nodeMeter) setState(s string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.state = s
}

// lane measures the calls for the items of one link. They don't overlap.
type lane struct {
	mu            sync.Mutex // held only briefly
	on            bool       // set from the start of the session to its end
	call          *call      // nil if there is none
	since         time.Time
	idle          time.Duration
	busy, blocked time.Duration
	in, out       int
}

// call is one call of the function of a node. The lane guards it.
type call struct {
	lane     *lane
	emitting int // the function can emit from several goroutines
}

// count adds the time since the last change. The caller must hold the lock.
func (l *lane) count(now time.Time) {
	d := max(0, now.Sub(l.since))
	switch {
	case l.call != nil && l.call.emitting > 0:
		l.blocked += d
	case l.call != nil:
		l.busy += d
	case l.on:
		l.idle += d
	}
	if now.After(l.since) {
		l.since = now
	}
}

func (l *lane) start(at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count(at)
	l.on = true
}

func (l *lane) stop(at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count(at)
	l.on = false
}

func (l *lane) begin() *call {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count(time.Now())
	l.in++
	l.call = &call{lane: l}
	return l.call
}

func (c *call) end() {
	c.lane.mu.Lock()
	defer c.lane.mu.Unlock()
	c.lane.count(time.Now())
	c.lane.call = nil
}

// emitBegin returns false if the call has ended.
func (c *call) emitBegin() bool {
	c.lane.mu.Lock()
	defer c.lane.mu.Unlock()
	if c.lane.call != c {
		return false
	}
	c.lane.count(time.Now())
	c.lane.out++
	c.emitting++
	return true
}

func (c *call) emitEnd() {
	c.lane.mu.Lock()
	defer c.lane.mu.Unlock()
	if c.lane.call == c {
		c.lane.count(time.Now())
	}
	c.emitting--
}

// tally counts the items of a link. A link that was removed and added again starts from zero, but the page must not.
type tally struct {
	link *glow.Link
	base int
}

// read returns what the page shows.
func (m *Monitor) read(name string, now time.Duration) stats {
	m.mu.Lock()
	defer m.mu.Unlock()

	all := stats{Kind: "network", Name: name, Now: now.Seconds(), Steps: []step{}, Edges: []edge{}}
	switch {
	case m.net == nil:
		all.Problem = "No network uses this monitor. Give its option to glow.New."
		return all
	case m.reused:
		all.Problem = "The option of this monitor was given to more than one network. This is the first one. Use a monitor for each."
	}
	all.Uptime = m.net.Uptime().Seconds()
	if m.failure != nil {
		all.Failure = &failed{Node: m.failure.node, Ago: time.Since(m.failure.at).Seconds()}
	}

	in := make(map[string]int) // items that have arrived at each node
	links := m.net.Links()
	slices.SortFunc(links, func(a, b *glow.Link) int {
		return cmp.Or(cmp.Compare(a.From(), b.From()), cmp.Compare(a.To(), b.To()))
	})
	for _, l := range links {
		key := [2]string{l.From(), l.To()}
		t := m.tallies[key]
		if t == nil {
			t = &tally{link: l}
			m.tallies[key] = t
		} else if t.link != l {
			t.base += t.link.Tally()
			t.link = l
		}
		n := t.base + l.Tally()
		all.Edges = append(all.Edges, edge{From: l.From(), To: l.To(), Items: n, Paused: l.Paused()})
		in[l.To()] += n
	}

	nodes := m.net.Nodes()
	slices.SortFunc(nodes, func(a, b *glow.Node) int { return cmp.Compare(a.Key(), b.Key()) })
	for _, node := range nodes {
		s := step{Key: node.Key(), Distributor: node.Distributor() && len(m.net.Egress(node.Key())) > 1, Lanes: []lanes{}}
		for _, l := range m.net.Ingress(node.Key()) {
			if !l.Paused() {
				s.Replicas++
			}
		}
		if n := m.nodes[node.Key()]; n != nil {
			n.read(&s, node.Uptime())
		}
		if s.Stream {
			s.In = in[node.Key()]
		}
		if s.Replicas == 0 && !slices.ContainsFunc(m.net.Egress(node.Key()), func(l *glow.Link) bool { return !l.Paused() }) {
			s.State = "unused" // what it did before doesn't matter
		}
		all.Steps = append(all.Steps, s)
	}
	return all
}

// read adds the numbers of the node.
func (n *nodeMeter) read(s *step, uptime time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	s.State, s.Stream = n.state, n.stream
	now := time.Now()
	if end := n.begun.Add(uptime); !n.called && end.Before(now) {
		now = end // it was never called, so nothing has told that it has ended
	}
	for from, l := range n.lanes {
		l.mu.Lock()
		l.count(now)
		t := lanes{From: from, In: l.in, Idle: l.idle.Seconds(), Busy: l.busy.Seconds(), Blocked: l.blocked.Seconds()}
		s.Out += l.out
		l.mu.Unlock()
		if n.stream {
			continue
		}
		s.Idle += t.Idle
		s.Busy += t.Busy
		s.Blocked += t.Blocked
		if !n.seed {
			s.In += t.In
			s.Lanes = append(s.Lanes, t)
		}
	}
	slices.SortFunc(s.Lanes, func(a, b lanes) int { return cmp.Compare(a.From, b.From) })
}
