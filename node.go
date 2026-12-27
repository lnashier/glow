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

// Node represents a node within the [Network].
//
// Node types:
//   - With no Links, Node is considered an isolated-node.
//   - With only egress Links, Node is considered a seed-node.
//   - With only ingress Links, Node is considered a terminal-node.
//   - With both egress and ingress Links, Node is considered a transit-node.
//
// Node operating modes:
//   - By default, a Node operates in broadcaster mode unless the distributor flag is set.
//     In broadcaster mode, Node broadcasts all incoming data to all outgoing links.
//     When the distributor flag is enabled, a Node distributes incoming data among its outgoing links.
//     Distributor mode is not functional for isolated and terminal nodes.
//   - By default, a Node operates in "push-pull" mode: the Network pushes data to BasicFunc,
//     and it waits for BasicFunc to return with output data, which is then forwarded to connected Node(s).
//     This behavior can be changed to "push-push" by setting the EmitFunc for the Node.
//     When EmitFunc is set, the Network pushes data to EmitFunc, and it emits zero or more data points back
//     to the Network through the supplied callback emit function.
//   - When StreamFunc is set, the function is called once and reads incoming data on its own.
//
// Concurrency:
//   - The Node function is called one at a time for the data coming over the same Link, in the order it was sent.
//   - Calls for different ingress links run concurrently. The function of a Node with more than one ingress Link
//     must be safe for concurrent use.
//
// Node going away:
//   - A Node can leave the running session by returning ErrNodeGoingAway from its function.
//     The function is not called for any more incoming data, and outgoing links are closed.
//     Data still sent to the Node is taken over by other nodes when the sender is a distributor,
//     and dropped when there is no other Node to receive it. The Node is back in the next session.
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

type NodeOpt func(*Node)

func (n *Node) Key() string {
	return n.key
}

// Uptime returns how long the Node has been running, or ran the last time.
func (n *Node) Uptime() time.Duration {
	up := n.session.times()
	return up.duration()
}

func (n *Node) apply(opt ...NodeOpt) {
	for _, o := range opt {
		o(n)
	}
}

// KeyFunc sets function to generate unique keys for the Node.
func KeyFunc(f func() string) NodeOpt {
	return func(n *Node) {
		n.key = f()
	}
}

// Key sets the key for the Node.
func Key(k string) NodeOpt {
	return func(n *Node) {
		n.key = k
	}
}

// Distributor enables a Node to distribute incoming data among its outgoing links.
func Distributor() NodeOpt {
	return func(n *Node) {
		n.distributor = true
	}
}

// BasicFunc is responsible for processing incoming data on the Node.
// Output from the Node is forwarded to downstream connected Node(s).
func BasicFunc(f func(ctx context.Context, data any) (any, error)) NodeOpt {
	return func(n *Node) {
		n.f = f
	}
}

// EmitFunc handles processing incoming data on the Node.
// It provides a callback where output data can be optionally emitted.
// Emitted data is forwarded to downstream connected Node(s).
func EmitFunc(f func(ctx context.Context, data any, emit func(any)) error) NodeOpt {
	return func(n *Node) {
		n.ef = f
	}
}

// StreamFunc processes all the data coming to the Node in a single call. It is for functions that depend on more than one
// data point or on time, such as batching.
//
// Data of all ingress links is received from the provided channel. It is closed when there is no more data, or when
// the context is done, so check the context to tell if all the data was received.
//
// The function can emit data until it returns. If it returns before the channel is closed, the Node goes away,
// see [ErrNodeGoingAway]. If the Node has no ingress links, the channel is already closed, use [EmitFunc] instead.
func StreamFunc(f func(ctx context.Context, in <-chan any, emit func(any)) error) NodeOpt {
	return func(n *Node) {
		n.sf = f
	}
}

// AddNode adds a new Node in the Network.
// Node key is retrieved from the provided [KeyFunc] function if not given.
func (n *Network) AddNode(opt ...NodeOpt) (string, error) {
	// check if session is in progress
	n.session.mu.RLock()
	defer n.session.mu.RUnlock()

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

// Node returns the node identified by the provided key.
func (n *Network) Node(k string) (*Node, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()

	node, ok := n.nodes[k]
	if !ok {
		return node, ErrNodeNotFound
	}

	return node, nil
}

// RemoveNode removes a node with provided key.
// A node can't be removed if it is linked to any other node in the Network.
func (n *Network) RemoveNode(k string) error {
	// check if session is in progress
	n.session.mu.RLock()
	defer n.session.mu.RUnlock()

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

// Nodes returns all the Node(s) in the Network.
func (n *Network) Nodes() []*Node {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return slices.Collect(maps.Values(n.nodes))
}

// Keys returns all the nodes as their unique keys in the Network.
// Network.Node should be called to get actual Node.
func (n *Network) Keys() []string {
	n.mu.RLock()
	defer n.mu.RUnlock()

	keys := make([]string, 0, len(n.nodes))
	for k := range n.nodes {
		keys = append(keys, k)
	}

	return keys
}

// Seeds returns all the nodes that have only egress Link(s).
// Network.Node should be called to get actual Node.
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

// Terminals returns all the nodes that have only ingress Link(s).
// Network.Node should be called to get actual Node.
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

// nodeUp runs the Node until its work is done or ctx is done.
// If the Node is a seed-node, it is also told to stop when the seedCtx of the run is done.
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
		// Downstream nodes should not wait for this Node.
		n.log.Debug("node is idle", "node", node.Key())
		n.closeEgress(node)
		return nil
	}

	node.session.begin()
	defer node.session.end()

	// Closed links tell downstream nodes that there is no more data. If the Node has failed or the run is ending,
	// data is not complete, so links are left open, and downstream nodes find out from their context.
	// The context of the run is checked too, as it is done slightly before the contexts made from it.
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

	// departed is closed when the Node goes away before its ingress links are closed.
	departed := make(chan struct{})
	depart := sync.OnceFunc(func() {
		close(departed)
	})
	// Abandoned ingress links are looked after until they are closed or the Node fails.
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
		if err := n.streamUp(ctx, node, ingress, egress, abandon); err != nil {
			return err
		}
		closeEgress()
		abandonWg.Wait()
	case len(ingress) == 0 && len(egress) > 0:
		n.log.Debug("node is up", "node", node.Key(), "role", "seed", "ingress", len(ingress), "egress", len(egress))
		defer n.log.Debug("node is down", "node", node.Key())

		// When the seed-node has EmitFunc set, the node function is called once.
		// The seed-node has the option to emit as many data points as needed during
		// this emission phase. After the Node emit function returns, the seed-node
		// gracefully shuts down, concluding its emission process. This mode allows
		// the seed-node to continuously emit data points before terminating its execution.
		nf := node.ef
		if nf == nil {
			// When the seed-node has BasicFunc set, the node function is invoked repeatedly
			// until it does not return ErrSeedingDone or ErrNodeGoingAway.
			// This indicates that the seed-node has completed its seeding process.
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
							// Nothing was produced as the seed-node was told to stop
							return nil
						}
						emit(nodeData)
					}
				}
			}
		}

		nf = n.wrap(node, nf)
		nodeWg, nodeCtx := errgroup.WithContext(ctx)
		nodeDataCh := make(chan any)

		// Node function is told to stop when seeding is stopped,
		// but data it has already produced is still sent.
		seedingCtx, seedingCancel := context.WithCancel(nodeCtx)
		defer seedingCancel()
		defer context.AfterFunc(r.seedCtx, seedingCancel)()

		nodeWg.Go(func() error {
			// There is no incoming data, so nothing is passed to node function.
			nodeErr := nf(seedingCtx, nil, func(nodeData any) {
				select {
				case <-nodeCtx.Done():
				case nodeDataCh <- nodeData:
				}
			})
			close(nodeDataCh)
			if errors.Is(nodeErr, context.Canceled) && r.seedCtx.Err() != nil && nodeCtx.Err() == nil {
				// Stopping is not a failure
				return nil
			}
			return nodeErr
		})

		nodeWg.Go(func() error {
			for {
				select {
				case <-nodeCtx.Done():
					return nil
				case nodeData, ok := <-nodeDataCh:
					if !ok {
						return nil
					}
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

		// When transit-node has EmitFunc set, the node function is called for every incoming data point.
		// Transit-node can choose to emit as many data points and return control back to get next incoming data point.
		nf := node.ef
		if nf == nil {
			// Turn basic function to emit function
			nf = func(ctx context.Context, in any, emit func(any)) error {
				out, err := node.f(ctx, in)
				if err != nil {
					return err
				}
				emit(out)
				return nil
			}
		}

		nf = n.wrap(node, nf)
		nodeWg, nodeCtx := errgroup.WithContext(ctx)

		for _, ingressLink := range ingress {
			nodeWg.Go(func() error {
				inDataWg, inDataCtx := errgroup.WithContext(nodeCtx)
				nodeDataCh := make(chan any)

				inDataWg.Go(func() error {
					for {
						select {
						case <-departed:
							close(nodeDataCh)
							return ErrNodeGoingAway
						default:
						}
						select {
						case <-departed:
							close(nodeDataCh)
							return ErrNodeGoingAway
						case <-inDataCtx.Done():
							return nil
						case inData, ok := <-ingressLink.ch.data:
							if !ok {
								close(nodeDataCh)
								return nil
							}
							ingressLink.tally.Add(1)
							n.logData(ctx, "data received", ingressLink.x, node, inData)

							nodeErr := nf(inDataCtx, inData, func(nodeData any) {
								select {
								case <-inDataCtx.Done():
								case nodeDataCh <- nodeData:
								}
							})
							if nodeErr != nil {
								close(nodeDataCh)
								return nodeErr
							}
						}
					}
				})

				inDataWg.Go(func() error {
					for {
						select {
						case <-inDataCtx.Done():
							return nil
						case nodeData, ok := <-nodeDataCh:
							if !ok {
								return nil
							}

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
		// Close egress links before waiting on abandoned ingress links.
		// In a loop, ingress links are closed only after egress links are closed.
		closeEgress()
		abandonWg.Wait()
	case len(ingress) > 0 && len(egress) == 0:
		n.log.Debug("node is up", "node", node.Key(), "role", "terminal", "ingress", len(ingress), "egress", len(egress))
		defer n.log.Debug("node is down", "node", node.Key())

		// A terminal-node behaves same in either scenario, the node function is called for every incoming data point.
		nf := node.ef
		if nf == nil {
			nf = func(ctx context.Context, in any, emit func(any)) error {
				// There is nowhere to send output of node function.
				// Therefore, output of terminal node is ignored.
				_, err := node.f(ctx, in)
				return err
			}
		}

		nf = n.wrap(node, nf)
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

// streamUp runs the Node that has StreamFunc set.
// Function abandon is called for ingress links that are still open when the Node goes away.
func (n *Network) streamUp(ctx context.Context, node *Node, ingress, egress []*Link, abandon func(*Link)) error {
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

	f := n.wrap(node, func(ctx context.Context, _ any, emit func(any)) error {
		return node.sf(ctx, in, emit)
	})
	nodeWg.Go(func() error {
		defer close(returned)
		err := f(nodeCtx, nil, func(data any) {
			n.send(nodeCtx, node, egress, data)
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

// send distributes or broadcasts data to the downstream nodes. It returns false if ctx is done first.
func (n *Network) send(ctx context.Context, node *Node, egress []*Link, data any) bool {
	if node.distributor {
		// All links share the same channel, any one of them will do.
		// The Node that gets the data is known only when it is received.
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

// refreshNodes renews the nodeSession and opens all outgoing Link(s) for all the Node(s).
func (n *Network) refreshNodes() {
	for _, node := range n.Nodes() {
		node.session.reset()
		n.refreshEgress(node)
	}
}
