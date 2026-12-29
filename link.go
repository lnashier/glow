package glow

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Link carries data from one node to another.
//
//   - A closed link has no more data. Links close when the sending node is done, and open again in the next session.
//   - A paused link carries no data until it is resumed, see [Network.PauseLink]. A node stays idle when all of its
//     incoming links are paused.
//   - A removed link carries no data until it is added again, see [Network.RemoveLink].
type Link struct {
	x       *Node
	y       *Node
	paused  atomic.Bool
	removed atomic.Bool
	ch      *channel
	size    int
	tally   atomic.Int64
}

// channel carries the data of a link.
// All outgoing links of a distributor share one channel, so it must be opened and closed as one.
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

// close closes the channel. It is safe to call it for every link that shares the channel.
func (c *channel) close() {
	c.once.Do(func() {
		close(c.data)
		c.closed = true
	})
}

// reopen makes a closed channel usable again, or changes its size. It must not be called while the network is running.
func (c *channel) reopen(size int) {
	if c.closed || c.size != size {
		c.size = size
		c.data = make(chan any, size)
		c.once = sync.Once{}
		c.closed = false
	}
}

// LinkOpt configures a [Link].
type LinkOpt func(*Link)

func (l *Link) apply(opt ...LinkOpt) {
	for _, o := range opt {
		o(l)
	}
}

// Size gives the link a buffer of k items. By default, the sender waits until the receiver takes the item.
// [Network.AddLink] returns [ErrBadLinkSize] if k is negative.
//
// All outgoing links of a [Distributor] share one buffer. It has the largest size set for any of them.
func Size(k int) LinkOpt {
	return func(l *Link) {
		l.size = k
	}
}

// From returns the key of the sending node.
func (l *Link) From() string {
	return l.x.Key()
}

// To returns the key of the receiving node.
func (l *Link) To() string {
	return l.y.Key()
}

// Tally returns how many items have passed over the link, in all sessions together. It is safe to call at any time.
func (l *Link) Tally() int {
	return int(l.tally.Load())
}

// Paused reports whether the link is paused, see [Network.PauseLink].
func (l *Link) Paused() bool {
	return l.paused.Load()
}

// linkKey is the key of the link in the context of a node function.
type linkKey struct{}

// withLink returns the context for the items of a link. It is made once in each session, not for each item.
func withLink(ctx context.Context, l *Link) context.Context {
	return context.WithValue(ctx, linkKey{}, l)
}

// LinkOf returns the link that an item came from. Call it with the context of the node function, or of a [Middleware].
//
// There is none for a seed node, as it gets no items, and for a node with a [StreamFunc], as it gets the items of all links from
// one channel.
func LinkOf(ctx context.Context) (*Link, bool) {
	l, ok := ctx.Value(linkKey{}).(*Link)
	return l, ok
}

// active reports whether data can flow over the link.
func (l *Link) active() bool {
	return !l.paused.Load() && !l.removed.Load()
}

// Uptime returns how long both ends of the link have been running, or how long they ran in the last session.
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

// AddLink connects two nodes. Data flows in the direction from -> to.
// A link that was removed earlier is replaced with a new one.
//
// AddLink returns [ErrNetworkRunning] if the network is running.
func (n *Network) AddLink(from, to string, opt ...LinkOpt) error {
	link := &Link{}
	link.apply(opt...)
	if link.size < 0 {
		return ErrBadLinkSize
	}

	if err := n.session.change(); err != nil {
		return err
	}
	defer n.session.changed()

	n.mu.Lock()
	defer n.mu.Unlock()

	if err := n.canLink(from, to); err != nil {
		return err
	}

	// Replace a removed link, as if the network was purged
	if old, _ := n.link(from, to); old != nil {
		if err := n.removeLink(old); err != nil {
			return err
		}
	}

	xNode, yNode := n.nodes[from], n.nodes[to]

	link.x, link.y = xNode, yNode

	if xNode.distributor {
		// All outgoing links of a distributor share one channel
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

// canLink returns an error if the nodes can't be connected. The caller must hold the lock of the network.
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

// RemoveLink disconnects two nodes. The link is still drawn, see [DOT], until [Network.Purge] is called.
//
// RemoveLink returns [ErrNetworkRunning] if the network is running.
func (n *Network) RemoveLink(from, to string) error {
	link, err := n.Link(from, to)
	if err != nil {
		return err
	}

	if err := n.session.change(); err != nil {
		return err
	}
	defer n.session.changed()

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

// PauseLink stops data from flowing over the link in the next sessions, until [Network.ResumeLink] is called.
//
// PauseLink returns [ErrNetworkRunning] if the network is running.
func (n *Network) PauseLink(from, to string) error {
	link, err := n.Link(from, to)
	if err != nil {
		return err
	}

	if link.paused.Load() {
		// parity with AddLink
		return ErrLinkAlreadyPaused
	}

	if err := n.session.change(); err != nil {
		return err
	}
	defer n.session.changed()

	n.mu.Lock()
	defer n.mu.Unlock()

	if !link.paused.CompareAndSwap(false, true) {
		return ErrLinkAlreadyPaused
	}

	return nil
}

// ResumeLink lets data flow over a paused link again.
//
// ResumeLink returns [ErrNetworkRunning] if the network is running.
func (n *Network) ResumeLink(from, to string) error {
	link, err := n.Link(from, to)
	if err != nil {
		return err
	}

	if err := n.session.change(); err != nil {
		return err
	}
	defer n.session.changed()

	n.mu.Lock()
	defer n.mu.Unlock()

	link.paused.Store(false)

	return nil
}

// Link returns the link between two nodes, or [ErrLinkNotFound].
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

// Links returns all links, in no particular order. Removed links are not included.
func (n *Network) Links() []*Link {
	n.mu.RLock()
	defer n.mu.RUnlock()

	var links []*Link
	for _, egress := range n.egress {
		links = append(links, connected(egress)...)
	}
	return links
}

// Ingress returns the incoming links of a node. Removed links are not included.
func (n *Network) Ingress(key string) []*Link {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return connected(n.ingress[key])
}

// Egress returns the outgoing links of a node. Removed links are not included.
func (n *Network) Egress(key string) []*Link {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return connected(n.egress[key])
}

// connected returns the links that are not removed. The caller must hold the lock of the network.
func connected(links map[string]*Link) []*Link {
	var all []*Link
	for _, link := range links {
		if !link.removed.Load() {
			all = append(all, link)
		}
	}
	return all
}

// allLinks returns all links, including the ones that are removed but not purged yet.
func (n *Network) allLinks() []*Link {
	n.mu.RLock()
	defer n.mu.RUnlock()

	var links []*Link
	for _, egress := range n.egress {
		links = slices.AppendSeq(links, maps.Values(egress))
	}
	return links
}

// closeEgress closes all outgoing links of the node.
func (n *Network) closeEgress(node *Node) {
	for _, link := range n.Egress(node.Key()) {
		link.ch.close()
	}
}

// refreshEgress opens all outgoing links of the node for a new session.
func (n *Network) refreshEgress(node *Node) {
	egress := n.Egress(node.Key())
	// Links of a distributor share a channel, the largest size counts
	size := make(map[*channel]int)
	for _, link := range egress {
		size[link.ch] = max(size[link.ch], link.size)
	}
	for ch, k := range size {
		ch.reopen(k)
		ch.readers.Store(0)
	}
	for _, link := range egress {
		if link.active() {
			link.ch.readers.Add(1)
		}
	}
}

// abandon is called when the receiving node goes away while the link is still open.
// If other nodes read from the same channel, they take over the remaining data.
// Otherwise, the data is dropped, so that the sending node is not blocked.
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
