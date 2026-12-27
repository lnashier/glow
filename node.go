package glow

import (
	"context"
	"errors"
	"golang.org/x/sync/errgroup"
	"maps"
	"slices"
	"sync"
	"time"
)

// Node runs a function on the data it receives. Its links decide its role:
//   - A seed node has only outgoing links. It produces data.
//   - A transit node has both. It processes data and passes it on.
//   - A terminal node has only incoming links. It consumes data.
//   - An isolated node has no links, see [IgnoreIsolatedNodes].
//
// A node has exactly one function: [BasicFunc], [EmitFunc] or [StreamFunc].
//
// By default, a node sends every item to all of its outgoing links. With [Distributor], each item goes to one of them.
//
// BasicFunc and EmitFunc are called one at a time for each incoming link, in the order the data was sent. Calls for
// different links run concurrently, so the function of a node with more than one incoming link must be safe for
// concurrent use.
//
// A node leaves the session when its function returns [ErrNodeGoingAway]. The function is not called again, and the
// outgoing links are closed. Data still sent to the node goes to the other nodes of the same distributor, or is dropped.
// The node is back in the next session.
type Node struct {
	key         string
	f           func(context.Context, any) (any, error)
	ef          func(context.Context, any, func(any)) error
	sf          func(context.Context, <-chan any, func(any)) error
	distributor bool
	session     nodeSession
}

type nodeSession struct {
	mu     sync.Mutex
	uptime uptime
}

func (s *nodeSession) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uptime.begin()
}

func (s *nodeSession) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uptime.end()
}

func (s *nodeSession) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uptime = uptime{}
}

func (s *nodeSession) times() uptime {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uptime
}

// NodeOpt configures a [Node].
type NodeOpt func(*Node)

// Key returns the unique key of the node.
func (n *Node) Key() string {
	return n.key
}

// Uptime returns how long the node has been running in the current session, or how long it ran in the last one.
func (n *Node) Uptime() time.Duration {
	up := n.session.times()
	return up.duration()
}

func (n *Node) apply(opt ...NodeOpt) {
	for _, o := range opt {
		o(n)
	}
}

// KeyFunc sets the key of the node to the result of f.
func KeyFunc(f func() string) NodeOpt {
	return func(n *Node) {
		n.key = f()
	}
}

// Key sets the key of the node. It must be unique in the network.
func Key(k string) NodeOpt {
	return func(n *Node) {
		n.key = k
	}
}

// Distributor makes the node send each item to only one of its outgoing links, whichever is ready first.
// By default, every item goes to all of them.
func Distributor() NodeOpt {
	return func(n *Node) {
		n.distributor = true
	}
}

// BasicFunc sets a function that returns one item for each item it receives.
// A nil result is sent as nil, it doesn't skip the item. Use [EmitFunc] to skip items.
//
// On a seed node, f is called with nil data again and again until it returns [ErrSeedingDone].
// On a terminal node, the result is ignored.
func BasicFunc(f func(ctx context.Context, data any) (any, error)) NodeOpt {
	return func(n *Node) {
		n.f = f
	}
}

// EmitFunc sets a function that emits zero or more items for each item it receives.
//
// On a seed node, f is called once, with nil data, and the node is done when it returns. It should return when its
// context is done.
//
// Don't call emit after f has returned, the data may be dropped. Wait for the goroutines that f has started.
func EmitFunc(f func(ctx context.Context, data any, emit func(any)) error) NodeOpt {
	return func(n *Node) {
		n.ef = f
	}
}

// StreamFunc sets a function that is called once and reads the data itself. Use it to keep state between items, to act on
// time, or to emit when the input ends, as batching does.
//
// Data of all incoming links arrives on in. The channel is closed when the input ends, but also when ctx is done. Check ctx
// to tell whether the input is complete.
//
// f can emit until it returns. If it returns before in is closed, the node leaves the session, see [ErrNodeGoingAway].
// On a seed node, in is already closed; use [EmitFunc] there instead.
func StreamFunc(f func(ctx context.Context, in <-chan any, emit func(any)) error) NodeOpt {
	return func(n *Node) {
		n.sf = f
	}
}

// AddNode adds a node and returns its key. The node needs a key, see [Key] and [KeyFunc], and exactly one function.
// It returns [ErrNetworkRunning] if the network is running.
func (n *Network) AddNode(opt ...NodeOpt) (string, error) {
	if err := n.session.change(); err != nil {
		return "", err
	}
	defer n.session.changed()

	n.mu.Lock()
	defer n.mu.Unlock()

	node := &Node{}
	node.apply(opt...)

	if len(node.Key()) == 0 {
		return node.Key(), ErrBadNodeKey
	}

	if _, ok := n.nodes[node.Key()]; ok {
		return node.Key(), ErrNodeAlreadyExists
	}

	functions := 0
	for _, set := range []bool{node.f != nil, node.ef != nil, node.sf != nil} {
		if set {
			functions++
		}
	}
	switch functions {
	case 0:
		return node.Key(), ErrNodeFunctionMissing
	case 1:
	default:
		return node.Key(), ErrTooManyNodeFunction
	}

	n.nodes[node.Key()] = node

	return node.Key(), nil
}

// Node returns the node with key k, or [ErrNodeNotFound].
func (n *Network) Node(k string) (*Node, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()

	node, ok := n.nodes[k]
	if !ok {
		return node, ErrNodeNotFound
	}

	return node, nil
}

// RemoveNode removes the node with key k. It returns [ErrNodeIsConnected] if the node still has links.
// Links removed with [Network.RemoveLink] count too, until [Network.Purge] is called.
//
// It returns [ErrNetworkRunning] if the network is running.
func (n *Network) RemoveNode(k string) error {
	if err := n.session.change(); err != nil {
		return err
	}
	defer n.session.changed()

	n.mu.Lock()
	defer n.mu.Unlock()

	return n.removeNode(k)
}

func (n *Network) removeNode(k string) error {
	if _, ok := n.nodes[k]; !ok {
		return ErrNodeNotFound
	}
	if len(n.ingress[k]) > 0 {
		return ErrNodeIsConnected
	}
	if len(n.egress[k]) > 0 {
		return ErrNodeIsConnected
	}
	delete(n.ingress, k) // just removing empty map
	delete(n.egress, k)  // just removing empty map
	delete(n.nodes, k)
	return nil
}

// Nodes returns all nodes, in no particular order.
func (n *Network) Nodes() []*Node {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return slices.Collect(maps.Values(n.nodes))
}

// Keys returns the keys of all nodes, in no particular order.
func (n *Network) Keys() []string {
	n.mu.RLock()
	defer n.mu.RUnlock()

	keys := make([]string, 0, len(n.nodes))
	for k := range n.nodes {
		keys = append(keys, k)
	}

	return keys
}

// Seeds returns the keys of the nodes that have only outgoing links.
func (n *Network) Seeds() []string {
	n.mu.RLock()
	defer n.mu.RUnlock()

	var keys []string

	for k := range n.nodes {
		if len(n.ingress[k]) == 0 && len(n.egress[k]) > 0 {
			keys = append(keys, k)
		}
	}

	return keys
}

// Terminals returns the keys of the nodes that have only incoming links.
func (n *Network) Terminals() []string {
	n.mu.RLock()
	defer n.mu.RUnlock()

	var keys []string

	for k := range n.nodes {
		if len(n.ingress[k]) > 0 && len(n.egress[k]) == 0 {
			keys = append(keys, k)
		}
	}

	return keys
}

// nodeUp runs the node until its work is done or ctx is done. A seed node also stops when r.seedCtx is done.
func (n *Network) nodeUp(ctx context.Context, r *run, node *Node) (err error) {

	removed := func(l *Link) bool {
		return l.removed.Load()
	}
	paused := func(l *Link) bool {
		return l.paused.Load()
	}
	ingress := slices.DeleteFunc(n.Ingress(node.Key()), removed)
	egress := slices.DeleteFunc(n.Egress(node.Key()), removed)
	isolated := len(ingress) == 0 && len(egress) == 0
	seed := len(ingress) == 0
	ingress = slices.DeleteFunc(ingress, paused)
	egress = slices.DeleteFunc(egress, paused)

	if isolated {
		if n.ignoreIsolatedNodes {
			return nil
		}
		return ErrIsolatedNodeFound
	}

	if len(ingress) == 0 && (!seed || len(egress) == 0) {
		// Links are paused, so there is no data to receive or nowhere to send it.
		// The next nodes should not wait for this one.
		n.log.Debug("node is idle", "node", node.Key())
		n.closeEgress(node)
		return nil
	}

	node.session.begin()
	defer node.session.end()

	// A closed link tells the next node that the input has ended. If this node fails or the run is cut short, the data is
	// incomplete, so the links stay open and the next nodes find out from their context.
	// Check the context of the run too, because it is done slightly before the contexts derived from it.
	closeEgress := func() {
		if ctx.Err() == nil && r.ctx.Err() == nil {
			n.closeEgress(node)
		}
	}
	defer func() {
		if err == nil {
			closeEgress()
		}
	}()

	// departed is closed when the node goes away before its incoming links are closed.
	departed := make(chan struct{})
	depart := sync.OnceFunc(func() {
		close(departed)
	})
	// Abandoned incoming links are drained until they are closed or the node fails.
	abandonCtx, abandonCancel := context.WithCancel(ctx)
	var abandonWg sync.WaitGroup
	defer abandonWg.Wait()
	defer abandonCancel()
	abandon := func(link *Link) {
		abandonWg.Add(1)
		go func() {
			defer abandonWg.Done()
			link.abandon(abandonCtx)
		}()
	}

	switch {
	case node.sf != nil:
		if err := n.streamUp(ctx, r, node, ingress, egress, abandon); err != nil {
			return err
		}
		closeEgress()
		abandonWg.Wait()
	case len(ingress) == 0 && len(egress) > 0:
		n.log.Debug("node is up", "node", node.Key(), "role", "seed", "ingress", len(ingress), "egress", len(egress))
		defer n.log.Debug("node is down", "node", node.Key())

		// An EmitFunc is called once, and the seed node is done when it returns.
		nf := node.ef
		if nf == nil {
			// A BasicFunc is called again and again until it returns ErrSeedingDone or ErrNodeGoingAway.
			nf = func(ctx context.Context, _ any, emit func(any)) error {
				for {
					select {
					case <-ctx.Done():
						return nil
					default:
						nodeData, nodeErr := node.f(ctx, nil)
						if nodeErr != nil {
							if errors.Is(nodeErr, ErrSeedingDone) || errors.Is(nodeErr, ErrNodeGoingAway) {
								return nil
							}
							return nodeErr
						}
						if nodeData == nil && ctx.Err() != nil {
							// The function was told to stop and has produced nothing
							return nil
						}
						emit(nodeData)
					}
				}
			}
		}

		nf = n.wrap(r, node, nf)
		nodeWg, nodeCtx := errgroup.WithContext(ctx)
		nodeDataCh := make(chan any)
		// emitCtx is done when the function has returned, data emitted after that is dropped
		emitCtx, returned := context.WithCancel(nodeCtx)
		defer returned()
		emitDone := emitCtx.Done()

		// The function is told to stop when seeding stops, but the data it has already produced is still sent.
		seedingCtx, seedingCancel := context.WithCancel(nodeCtx)
		defer seedingCancel()
		defer context.AfterFunc(r.seedCtx, seedingCancel)()

		nodeWg.Go(func() error {
			// A seed node has no incoming data to pass to the function.
			defer returned()
			nodeErr := nf(seedingCtx, nil, func(nodeData any) {
				select {
				case <-emitDone:
				case nodeDataCh <- nodeData:
				}
			})
			if errors.Is(nodeErr, context.Canceled) && r.seedCtx.Err() != nil && nodeCtx.Err() == nil {
				// Stopping is not a failure
				return nil
			}
			return nodeErr
		})

		nodeWg.Go(func() error {
			for {
				select {
				case <-emitDone:
					return nil
				case nodeData := <-nodeDataCh:
					if !n.send(ctx, node, egress, nodeData) {
						return nil
					}
				}
			}
		})

		if err := nodeWg.Wait(); err != nil {
			if errors.Is(err, ErrSeedingDone) || errors.Is(err, ErrNodeGoingAway) {
				n.log.Debug("node is done", "node", node.Key(), "reason", err)
				return nil
			}
			n.log.Debug("node failed", "node", node.Key(), "err", err)
			return err
		}
	case len(ingress) > 0 && len(egress) > 0:
		n.log.Debug("node is up", "node", node.Key(), "role", "transit", "ingress", len(ingress), "egress", len(egress))
		defer n.log.Debug("node is down", "node", node.Key())

		// The function is called for every incoming item, and can emit any number of items.
		nf := node.ef
		if nf == nil {
			// Turn a BasicFunc into an EmitFunc
			nf = func(ctx context.Context, in any, emit func(any)) error {
				out, err := node.f(ctx, in)
				if err != nil {
					return err
				}
				emit(out)
				return nil
			}
		}

		nf = n.wrap(r, node, nf)
		nodeWg, nodeCtx := errgroup.WithContext(ctx)

		for _, ingressLink := range ingress {
			nodeWg.Go(func() error {
				inDataWg, inDataCtx := errgroup.WithContext(nodeCtx)
				nodeDataCh := make(chan any)
				// emitCtx is done after the last call, data emitted after that is dropped
				emitCtx, finished := context.WithCancel(inDataCtx)
				defer finished()
				emitDone := emitCtx.Done()

				inDataWg.Go(func() error {
					defer finished()
					for {
						select {
						case <-departed:
							return ErrNodeGoingAway
						default:
						}
						select {
						case <-departed:
							return ErrNodeGoingAway
						case <-inDataCtx.Done():
							return nil
						case inData, ok := <-ingressLink.ch.data:
							if !ok {
								return nil
							}
							ingressLink.tally.Add(1)
							n.logData(ctx, "data received", ingressLink.x, node, inData)

							nodeErr := nf(inDataCtx, inData, func(nodeData any) {
								select {
								case <-emitDone:
								case nodeDataCh <- nodeData:
								}
							})
							if nodeErr != nil {
								return nodeErr
							}
						}
					}
				})

				inDataWg.Go(func() error {
					for {
						select {
						case <-emitDone:
							return nil
						case nodeData := <-nodeDataCh:
							if !n.send(nodeCtx, node, egress, nodeData) {
								return nil
							}
						}
					}
				})

				if err := inDataWg.Wait(); err != nil {
					if errors.Is(err, ErrNodeGoingAway) {
						n.log.Debug("node is going away", "node", node.Key())
						depart()
						abandon(ingressLink)
						return nil
					}
					n.log.Debug("node failed", "node", node.Key(), "from", ingressLink.x.Key(), "err", err)
					return err
				}

				return nil
			})
		}

		if err := nodeWg.Wait(); err != nil {
			return err
		}
		// Close the outgoing links before waiting for the abandoned incoming ones.
		// In a cycle, the incoming links close only after the outgoing ones.
		closeEgress()
		abandonWg.Wait()
	case len(ingress) > 0 && len(egress) == 0:
		n.log.Debug("node is up", "node", node.Key(), "role", "terminal", "ingress", len(ingress), "egress", len(egress))
		defer n.log.Debug("node is down", "node", node.Key())

		// The function is called for every incoming item. Both forms behave the same, because there is nowhere to send data.
		nf := node.ef
		if nf == nil {
			nf = func(ctx context.Context, in any, emit func(any)) error {
				_, err := node.f(ctx, in)
				return err
			}
		}

		nf = n.wrap(r, node, nf)
		nodeWg, nodeCtx := errgroup.WithContext(ctx)

		for _, ingressLink := range ingress {
			nodeWg.Go(func() error {
				for {
					select {
					case <-departed:
						abandon(ingressLink)
						return nil
					default:
					}
					select {
					case <-departed:
						abandon(ingressLink)
						return nil
					case <-nodeCtx.Done():
						return nil
					case inData, ok := <-ingressLink.ch.data:
						if !ok {
							return nil
						}
						ingressLink.tally.Add(1)
						n.logData(ctx, "data received", ingressLink.x, node, inData)

						nodeErr := nf(nodeCtx, inData, func(any) {})
						if nodeErr != nil {
							if errors.Is(nodeErr, ErrNodeGoingAway) {
								n.log.Debug("node is going away", "node", node.Key())
								depart()
								abandon(ingressLink)
								return nil
							}
							n.log.Debug("node failed", "node", node.Key(), "from", ingressLink.x.Key(), "err", nodeErr)
							return nodeErr
						}
						n.logData(ctx, "data consumed", ingressLink.x, node, inData)
					}
				}
			})
		}

		if err := nodeWg.Wait(); err != nil {
			return err
		}
		abandonWg.Wait()
	}

	return nil
}

// streamUp runs a node that has a StreamFunc.
// It calls abandon for the incoming links that are still open when the node goes away.
func (n *Network) streamUp(ctx context.Context, r *run, node *Node, ingress, egress []*Link, abandon func(*Link)) error {
	n.log.Debug("node is up", "node", node.Key(), "role", "stream", "ingress", len(ingress), "egress", len(egress))
	defer n.log.Debug("node is down", "node", node.Key())

	nodeWg, nodeCtx := errgroup.WithContext(ctx)
	in := make(chan any)
	returned := make(chan struct{})

	var ingressWg sync.WaitGroup
	for _, link := range ingress {
		ingressWg.Add(1)
		nodeWg.Go(func() error {
			defer ingressWg.Done()
			for {
				select {
				case <-returned:
					abandon(link)
					return nil
				case <-nodeCtx.Done():
					return nil
				case data, ok := <-link.ch.data:
					if !ok {
						return nil
					}
					link.tally.Add(1)
					n.logData(ctx, "data received", link.x, node, data)
					select {
					case <-returned:
						abandon(link)
						return nil
					case <-nodeCtx.Done():
						return nil
					case in <- data:
					}
				}
			}
		})
	}
	nodeWg.Go(func() error {
		ingressWg.Wait()
		close(in)
		return nil
	})

	f := n.wrap(r, node, func(ctx context.Context, _ any, emit func(any)) error {
		return node.sf(ctx, in, emit)
	})
	nodeWg.Go(func() error {
		defer close(returned)
		out := newOutlet(nodeCtx)
		defer out.close()
		err := f(nodeCtx, nil, func(data any) {
			out.send(func(ctx context.Context) {
				n.send(ctx, node, egress, data)
			})
		})
		if errors.Is(err, ErrNodeGoingAway) {
			n.log.Debug("node is going away", "node", node.Key())
			return nil
		}
		return err
	})

	if err := nodeWg.Wait(); err != nil {
		n.log.Debug("node failed", "node", node.Key(), "err", err)
		return err
	}
	return nil
}

// outlet lets a function send data directly to the links, but only until it is closed.
// Links are closed after that, and sending over a closed link would crash the process.
type outlet struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	closed  bool
	sending sync.WaitGroup
}

func newOutlet(ctx context.Context) *outlet {
	o := &outlet{}
	o.ctx, o.cancel = context.WithCancel(ctx)
	return o
}

// send calls f, or does nothing if the outlet is closed.
func (o *outlet) send(f func(context.Context)) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.sending.Add(1)
	o.mu.Unlock()

	defer o.sending.Done()
	f(o.ctx)
}

// close drops the data that is still being sent, and waits until nothing uses the links.
func (o *outlet) close() {
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()

	o.cancel()
	o.sending.Wait()
}

// send passes data to the next nodes. It returns false if ctx is done first.
func (n *Network) send(ctx context.Context, node *Node, egress []*Link, data any) bool {
	if node.distributor {
		// All links share one channel, so any of them will do.
		// Which node gets the data is known only when it is received.
		egress = egress[:1]
	}
	for _, link := range egress {
		select {
		case <-ctx.Done():
			return false
		case link.ch.data <- data:
			if !node.distributor {
				n.logData(ctx, "data sent", node, link.y, data)
			}
		}
	}
	return true
}

// refreshNodes prepares all nodes and their outgoing links for a new session.
func (n *Network) refreshNodes() {
	for _, node := range n.Nodes() {
		node.session.reset()
		n.refreshEgress(node)
	}
}
