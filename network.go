package glow

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sync/errgroup"
	"sync"
	"time"
)

// Network represents nodes and their links.
type Network struct {
	mu                  *sync.RWMutex
	session             *session
	log                 func(format string, a ...any)
	verbose             bool                        // set when log does something
	nodes               map[string]*Node            // stores all nodes
	ingress             map[string]map[string]*Link // stores all ingress links for all nodes.
	egress              map[string]map[string]*Link // stores all egress links for all nodes.
	stopGracetime       time.Duration
	ignoreIsolatedNodes bool
	preventCycles       bool
}

type NetworkOpt func(*Network)

// Verbose enables Network to send logs to stdout.
func Verbose() NetworkOpt {
	return func(n *Network) {
		n.verbose = true
		n.log = func(format string, a ...any) {
			fmt.Println(fmt.Sprintf("[%s] %s", time.Now().Format("2006-01-02 15:04:05.000"), fmt.Sprintf(format, a...)))
		}
	}
}

// IgnoreIsolatedNodes allows the Network to run even when there are isolated nodes.
func IgnoreIsolatedNodes() NetworkOpt {
	return func(n *Network) {
		n.ignoreIsolatedNodes = true
	}
}

// StopGracetime sets the grace period for which the Network waits for data in progress to be processed
// before stopping. See Network.Stop.
func StopGracetime(t time.Duration) NetworkOpt {
	return func(n *Network) {
		n.stopGracetime = t
	}
}

// PreventCycles ensures the Network remains a Directed Acyclic Graph (DAG).
func PreventCycles() NetworkOpt {
	return func(n *Network) {
		n.preventCycles = true
	}
}

// New creates a new [Network].
func New(opt ...NetworkOpt) *Network {
	net := &Network{
		mu:      &sync.RWMutex{},
		session: &session{},
		log:     func(format string, a ...any) {},
		nodes:   make(map[string]*Node),
		ingress: make(map[string]map[string]*Link),
		egress:  make(map[string]map[string]*Link),
	}
	net.apply(opt...)
	return net
}

// Start runs the Network. It blocks until all the nodes are done, a Node fails or the Network is stopped.
//
// It returns
//   - nil, if all the nodes are done or the Network is stopped with Stop.
//   - the context error, if the provided context is done first.
//   - the Node error, if a Node fails.
//
// When the provided context is done, communications are terminated without a grace period.
func (n *Network) Start(ctx context.Context) error {
	n.session.mu.Lock()
	n.log("Network coming up")
	defer n.session.mu.Unlock()
	defer n.log("Network shut down")

	r := n.session.begin(ctx)
	if r == nil {
		n.log("Network was stopped before start")
		return nil
	}

	err := n.up(r)
	forced := r.ctx.Err() != nil
	stopped := n.session.end(r)

	switch {
	case stopped && forced && errors.Is(err, context.Canceled):
		// nodes may return the context error when they are told to stop
		return nil
	case err != nil:
		return err
	case !stopped:
		return ctx.Err()
	}
	return nil
}

// up runs all the nodes and waits for them.
func (n *Network) up(r *run) error {
	n.refreshNodes()

	nodes := n.Nodes()
	if len(nodes) == 0 {
		return ErrEmptyNetwork
	}

	n.log("Nodes: %d", len(nodes))

	wg, netCtx := errgroup.WithContext(r.ctx)

	for _, node := range nodes {
		wg.Go(func() error {
			return n.nodeUp(netCtx, r.seedCtx, node)
		})
	}

	return wg.Wait()
}

// Stop signals the Network to cease all communications.
//
// Without a grace period, communications are terminated right away.
// With a grace period (see StopGracetime), seed nodes are told to stop first, and data already in the Network
// is processed. Communications are terminated if that takes longer than the grace period. Stop returns when
// data is processed or the grace period is over, so a Node function should not wait for it.
//
// If the Network has never been started, the next Start returns right away.
// Stopping the Network after it has shut down has no effect.
func (n *Network) Stop() error {
	n.log("Stopping network")
	defer n.log("Network signaled to stop")

	if r := n.session.stop(n.stopGracetime); r != nil {
		<-r.ctx.Done()
	}
	return nil
}

// Purge cleans up the Network by removing isolated Node(s) and removed Link(s).
func (n *Network) Purge() error {
	// check if the session is in progress
	n.session.mu.RLock()
	defer n.session.mu.RUnlock()

	keys := n.Keys()
	links := n.Links()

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

// Uptime returns how long the Network has been running, or ran the last time.
func (n *Network) Uptime() time.Duration {
	return n.session.duration()
}

func (n *Network) apply(opt ...NetworkOpt) {
	for _, o := range opt {
		o(n)
	}
}
