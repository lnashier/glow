package glow

import (
	"context"
	"errors"
	"golang.org/x/sync/errgroup"
	"log/slog"
	"sync"
	"time"
)

// Network is a set of nodes connected by links. Create one with [New], add nodes and links, then call [Network.Start].
//
// A running network can't be changed. Methods that add, remove, pause or resume nodes and links return
// [ErrNetworkRunning] until [Network.Start] has returned.
type Network struct {
	mu                  *sync.RWMutex
	session             *session
	log                 *slog.Logger
	middleware          []func(string, NodeFunc) NodeFunc
	nodes               map[string]*Node            // stores all nodes
	ingress             map[string]map[string]*Link // stores all ingress links for all nodes.
	egress              map[string]map[string]*Link // stores all egress links for all nodes.
	stopGracetime       time.Duration
	stopOnDone          bool
	ignoreIsolatedNodes bool
	preventCycles       bool
}

// NetworkOpt configures a [Network].
type NetworkOpt func(*Network)

// IgnoreIsolatedNodes lets the network run with nodes that have no links. Their functions are not called.
// By default, [Network.Start] returns [ErrIsolatedNodeFound].
func IgnoreIsolatedNodes() NetworkOpt {
	return func(n *Network) {
		n.ignoreIsolatedNodes = true
	}
}

// StopGracetime gives the network up to t to process the data in progress when it is stopped.
// By default, [Network.Stop] drops that data.
//
// When the grace period runs out, the remaining data is dropped, and [Network.Start] returns [ErrGraceExceeded].
func StopGracetime(t time.Duration) NetworkOpt {
	return func(n *Network) {
		n.stopGracetime = t
	}
}

// StopOnDone stops the network gracefully when the context passed to [Network.Start] is done, as if [Network.Stop] was
// called. Start then returns nil, or [ErrGraceExceeded]. It works well with [os/signal.NotifyContext].
//
// By default, a done context ends the session right away, and Start returns the context error.
//
// Node functions still get the values of the context, but not its deadline.
func StopOnDone() NetworkOpt {
	return func(n *Network) {
		n.stopOnDone = true
	}
}

// PreventCycles makes [Network.AddLink] return [ErrCyclesNotAllowed] for a link that would close a cycle.
func PreventCycles() NetworkOpt {
	return func(n *Network) {
		n.preventCycles = true
	}
}

// New creates an empty [Network].
func New(opt ...NetworkOpt) *Network {
	net := &Network{
		mu:      &sync.RWMutex{},
		session: &session{},
		log:     slog.New(slog.DiscardHandler),
		nodes:   make(map[string]*Node),
		ingress: make(map[string]map[string]*Link),
		egress:  make(map[string]map[string]*Link),
	}
	net.apply(opt...)
	return net
}

// Start runs the network, and blocks until all nodes are done, a node fails, or the network is stopped.
// If the network is already running, Start waits for that session to end first, so a node function must not call it.
//
// It returns:
//   - nil, if all nodes are done or the network was stopped with [Network.Stop]
//   - [ErrGraceExceeded], if the network was stopped and [StopGracetime] was too short to process all data
//   - the context error, if ctx is done first and [StopOnDone] is not set
//   - a [NodeError], if a node fails
//
// Errors that nodes return after they were cut short are not failures. They are only logged.
//
// When ctx is done, the session ends right away, without a grace period, unless [StopOnDone] is set.
func (n *Network) Start(ctx context.Context) error {
	n.session.mu.Lock()
	n.log.Debug("network is starting")
	defer n.session.mu.Unlock()
	defer n.log.Debug("network is down")

	runCtx := ctx
	if n.stopOnDone {
		runCtx = context.WithoutCancel(ctx)
	}
	r := n.session.begin(runCtx)
	if r == nil {
		n.log.Debug("network was stopped before start")
		return nil
	}
	if n.stopOnDone {
		defer context.AfterFunc(ctx, func() {
			n.log.Debug("network is stopping", "grace", n.stopGracetime, "reason", context.Cause(ctx))
			n.session.stopRun(r, n.stopGracetime)
		})()
	}

	err := n.up(r)
	cutShort := r.ctx.Err() != nil
	stopped, graceExceeded := n.session.end(r)

	switch {
	case err != nil:
		return err
	case stopped && cutShort && graceExceeded:
		return ErrGraceExceeded
	case stopped:
		return nil
	}
	return runCtx.Err()
}

// up runs all nodes and waits for them. It returns the first failure.
func (n *Network) up(r *run) error {
	n.refreshNodes()

	nodes := n.Nodes()
	if len(nodes) == 0 {
		return ErrEmptyNetwork
	}

	n.log.Debug("network is up", "nodes", len(nodes))

	r.looped = n.looped()
	wg, netCtx := errgroup.WithContext(r.ctx)

	var mu sync.Mutex
	var failure error
	for _, node := range nodes {
		wg.Go(func() error {
			err := n.nodeUp(netCtx, r, node)
			if err != nil && !errors.Is(err, errCutShort) {
				mu.Lock()
				defer mu.Unlock()
				if failure == nil {
					failure = &NodeError{Node: node.Key(), Err: err}
				}
			}
			return err
		})
	}

	_ = wg.Wait()
	// Links are left open by nodes that didn't finish their work
	for _, node := range nodes {
		n.closeEgress(node)
	}
	return failure
}

// Stop ends the current session.
//
// By default, the session ends right away and data in progress is dropped. With [StopGracetime], seed nodes stop first,
// and Stop waits until the remaining data is processed or the grace period runs out. Don't call it from a node function
// then, use a new goroutine.
//
// Node functions can still be running when Stop returns. Wait for [Network.Start] to return before closing the resources
// they use.
//
// If the network has never been started, the next Start returns right away. If the last session has already ended, Stop
// does nothing.
func (n *Network) Stop() error {
	n.log.Debug("network is stopping", "grace", n.stopGracetime)

	if r := n.session.stop(n.stopGracetime); r != nil {
		<-r.ctx.Done()
	}
	return nil
}

// Purge deletes the links removed with [Network.RemoveLink], then all nodes that have no links.
// It returns [ErrNetworkRunning] if the network is running.
func (n *Network) Purge() error {
	if err := n.session.change(); err != nil {
		return err
	}
	defer n.session.changed()

	keys := n.Keys()
	links := n.allLinks()

	n.mu.Lock()
	defer n.mu.Unlock()

	// clean up removed links
	for _, link := range links {
		if link.removed.Load() {
			err := n.removeLink(link)
			if err != nil {
				return err
			}
		}
	}

	// now clean up nodes
	for _, key := range keys {
		if len(n.ingress[key]) == 0 && len(n.egress[key]) == 0 {
			err := n.removeNode(key)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// Uptime returns how long the current session has been running, or how long the last one ran.
func (n *Network) Uptime() time.Duration {
	return n.session.duration()
}

func (n *Network) apply(opt ...NetworkOpt) {
	for _, o := range opt {
		o(n)
	}
}
