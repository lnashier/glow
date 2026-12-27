package glow

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Link captures the connection between two nodes.
// Data flows from x to y over the Link.
// A Link can have 3 states:
//   - Closed - The Link enters the closed state when the Link.From Node goes away.
//     The Link remains in this state until a new session (Network.Start) or system restart.
//   - Paused - The Link enters the paused state when Network.PauseLink is called.
//     A Node with all of its ingress links paused stays idle, its function is not called.
//     The Link remains in this state until resumed (Network.ResumeLink) or system restart.
//   - Removed - The Link enters the removed state when Network.RemoveLink is called.
//     The Link remains in this state until added back (Network.AddLink) or system restart.
type Link struct {
	x       *Node
	y       *Node
	paused  atomic.Bool
	removed atomic.Bool
	ch      *channel
	size    int
	tally   atomic.Int64
}

// channel carries data over the Link.
// All egress links of a distributor Node share one channel, so it must be opened and closed as one.
type channel struct {
	data   chan any
	size   int
	once   sync.Once
	closed bool
	// readers is the number of nodes still reading from the channel in the current session
	readers atomic.Int64
}

func newChannel(size int) *channel {
	return &channel{
		data: make(chan any, size),
		size: size,
	}
}

// close closes the channel, it is safe to call it for every Link sharing the channel.
func (c *channel) close() {
	c.once.Do(func() {
		close(c.data)
		c.closed = true
	})
}

// reopen makes a closed channel usable again, it does nothing if the channel is already open.
func (c *channel) reopen() {
	if c.closed {
		c.data = make(chan any, c.size)
		c.once = sync.Once{}
		c.closed = false
	}
}

type LinkOpt func(*Link)

func (l *Link) apply(opt ...LinkOpt) {
	for _, o := range opt {
		o(l)
	}
}

// Size sets bandwidth for the Link.
func Size(k int) LinkOpt {
	return func(l *Link) {
		l.size = k
	}
}

// From returns the key of the Node that sends data over the Link.
func (l *Link) From() string {
	return l.x.Key()
}

// To returns the key of the Node that receives data over the Link.
func (l *Link) To() string {
	return l.y.Key()
}

// Tally returns the total count of data transmitted over the link thus far.
func (l *Link) Tally() int {
	return int(l.tally.Load())
}

// active returns true if data can flow over the Link.
func (l *Link) active() bool {
	return !l.paused.Load() && !l.removed.Load()
}

// Uptime returns how long both ends of the Link have been running, or ran the last time.
func (l *Link) Uptime() time.Duration {
	if !l.active() {
		return 0
	}
	x, y := l.x.session.times(), l.y.session.times()
	if !x.start.IsZero() && !y.start.IsZero() {
		stop := x.stop
		if stop.IsZero() {
			stop = y.stop
		}
		if stop.IsZero() {
			stop = time.Now()
		}
		return stop.Sub(y.start)
	}

	return 0
}

// AddLink connects from-node to to-node.
// Once the Link is made, nodes are said to be communicating over the Link in the direction from -> to.
// If the Link was removed earlier, it is replaced with a new Link.
// See:
//   - RemoveLink
//   - PauseLink
//   - ResumeLink
func (n *Network) AddLink(from, to string, opt ...LinkOpt) error {
	// Fail early, without waiting for the session in progress
	n.mu.RLock()
	err := n.canLink(from, to)
	n.mu.RUnlock()
	if err != nil {
		return err
	}

	// check if the session is in progress
	n.session.mu.RLock()
	defer n.session.mu.RUnlock()

	n.mu.Lock()
	defer n.mu.Unlock()

	// Network could have been modified while waiting
	if err = n.canLink(from, to); err != nil {
		return err
	}

	// A removed Link is replaced, as if the Network was purged
	if link, _ := n.link(from, to); link != nil {
		if err = n.removeLink(link); err != nil {
			return err
		}
	}

	xNode, yNode := n.nodes[from], n.nodes[to]

	link := &Link{
		x: xNode,
		y: yNode,
	}
	link.apply(opt...)

	if xNode.distributor {
		// if there exists another egress for node-x, then get an existing channel
		if xEgress := n.egress[xNode.Key()]; len(xEgress) > 0 {
			for _, xLink := range xEgress {
				link.ch = xLink.ch
				break
			}
		}
	}

	if link.ch == nil {
		link.ch = newChannel(link.size)
	}

	if _, ok := n.egress[from]; !ok {
		n.egress[from] = make(map[string]*Link)
	}
	n.egress[from][to] = link

	if _, ok := n.ingress[to]; !ok {
		n.ingress[to] = make(map[string]*Link)
	}
	n.ingress[to][from] = link

	return nil
}

// canLink checks if from-node can be connected to to-node. Network must be locked by the caller.
func (n *Network) canLink(from, to string) error {
	if link, _ := n.link(from, to); link != nil && !link.removed.Load() {
		return ErrLinkAlreadyExists
	}
	for _, key := range []string{from, to} {
		if _, ok := n.nodes[key]; !ok {
			return ErrNodeNotFound
		}
	}
	if n.preventCycles && n.checkCycle(from, to) {
		return ErrCyclesNotAllowed
	}
	return nil
}

// RemoveLink disconnects "from" Node and "to" Node.
// See:
//   - AddLink
//   - PauseLink
//   - ResumeLink
func (n *Network) RemoveLink(from, to string) error {
	link, err := n.Link(from, to)
	if err != nil {
		return err
	}

	// check if the session is in progress
	n.session.mu.RLock()
	defer n.session.mu.RUnlock()

	n.mu.Lock()
	defer n.mu.Unlock()

	link.removed.Store(true)

	return nil
}

func (n *Network) removeLink(l *Link) error {
	delete(n.ingress[l.y.Key()], l.x.Key())
	delete(n.egress[l.x.Key()], l.y.Key())
	return nil
}

// PauseLink pauses communication from Node and to Node.
// See:
//   - AddLink
//   - ResumeLink
//   - RemoveLink
func (n *Network) PauseLink(from, to string) error {
	link, err := n.Link(from, to)
	if err != nil {
		return err
	}

	if link.paused.Load() {
		// parity with AddLink
		return ErrLinkAlreadyPaused
	}

	// check if the session is in progress
	n.session.mu.RLock()
	defer n.session.mu.RUnlock()

	n.mu.Lock()
	defer n.mu.Unlock()

	if !link.paused.CompareAndSwap(false, true) {
		return ErrLinkAlreadyPaused
	}

	return nil
}

// ResumeLink resumes communication from node and to node.
// See:
//   - PauseLink
func (n *Network) ResumeLink(from, to string) error {
	link, err := n.Link(from, to)
	if err != nil {
		return err
	}

	// check if the session is in progress
	n.session.mu.RLock()
	defer n.session.mu.RUnlock()

	n.mu.Lock()
	defer n.mu.Unlock()

	link.paused.Store(false)

	return nil
}

// Link returns connection between from and to nodes if any.
func (n *Network) Link(from, to string) (*Link, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()

	link, err := n.link(from, to)
	if err != nil {
		return nil, err
	}
	if link.removed.Load() {
		return nil, ErrLinkNotFound
	}

	return link, nil
}

func (n *Network) link(from, to string) (*Link, error) {
	outLinks, ok := n.egress[from]
	if !ok {
		return nil, ErrLinkNotFound
	}
	link, ok := outLinks[to]
	if !ok {
		return nil, ErrLinkNotFound
	}
	return link, nil
}

// Links returns all the links in the Network.
func (n *Network) Links() []*Link {
	n.mu.RLock()
	defer n.mu.RUnlock()

	var links []*Link
	for _, outLinks := range n.egress {
		for _, link := range outLinks {
			links = append(links, link)
		}
	}

	return links
}

// Ingress returns all the ingress links for the Node.
func (n *Network) Ingress(key string) []*Link {
	n.mu.RLock()
	defer n.mu.RUnlock()

	ingress := n.ingress[key]
	if len(ingress) < 1 {
		return nil
	}

	var links []*Link
	for _, link := range ingress {
		links = append(links, link)
	}

	return links
}

// Egress returns all the egress links for the Node.
func (n *Network) Egress(key string) []*Link {
	n.mu.RLock()
	defer n.mu.RUnlock()

	egress := n.egress[key]
	if len(egress) < 1 {
		return nil
	}

	var links []*Link
	for _, link := range egress {
		links = append(links, link)
	}

	return links
}

// closeEgress closes all outgoing Link(s) for the Node.
func (n *Network) closeEgress(node *Node) {
	for _, link := range n.Egress(node.Key()) {
		link.ch.close()
	}
}

// refreshEgress opens all outgoing Link(s) for the Node.
func (n *Network) refreshEgress(node *Node) {
	egress := n.Egress(node.Key())
	for _, link := range egress {
		link.ch.reopen()
		link.ch.readers.Store(0)
	}
	for _, link := range egress {
		if link.active() {
			link.ch.readers.Add(1)
		}
	}
}

// abandon is called when the receiving Node goes away while the Link is still open.
// If other nodes read from the same channel, they take over the remaining data.
// Otherwise, the remaining data is dropped so that the sending Node is not blocked.
func (l *Link) abandon(ctx context.Context) {
	if l.ch.readers.Add(-1) > 0 {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-l.ch.data:
			if !ok {
				return
			}
			l.tally.Add(1)
		}
	}
}
