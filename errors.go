package glow

import (
	"errors"
	"fmt"
)

// Errors of the network.
var (
	// ErrEmptyNetwork is returned by [Network.Start] when the network has no nodes.
	ErrEmptyNetwork = errors.New("network is empty")
	// ErrNetworkRunning is returned when a running network is changed. Wait for [Network.Start] to return first.
	ErrNetworkRunning = errors.New("network is running")
	// ErrGraceExceeded is returned by [Network.Start] when the network was stopped, and the grace period ran out before all
	// data was processed. The remaining data was dropped. See [StopGracetime].
	ErrGraceExceeded = errors.New("grace period exceeded")
	// ErrNetworkNeedPurging is not returned anymore.
	//
	// Deprecated: Removed links can be added back without purging.
	ErrNetworkNeedPurging = errors.New("network needs purging")
)

// Errors of nodes.
var (
	// ErrNodeNotFound is returned when there is no node with the given key.
	ErrNodeNotFound = errors.New("node not found")
	// ErrBadNodeKey is returned when a node is added without a key.
	ErrBadNodeKey = errors.New("bad node key")
	// ErrNodeAlreadyExists is returned when the key of a new node is taken.
	ErrNodeAlreadyExists = errors.New("node already exists")
	// ErrNodeIsConnected is returned when a node can't be removed because it still has links.
	ErrNodeIsConnected = errors.New("node is connected")
	// ErrSeedingDone is returned by the function of a seed node when it has no more data. It is not a failure.
	ErrSeedingDone = errors.New("seeding is done")
	// ErrNodeGoingAway is returned by a node function to leave the session. It is not a failure, see [Node].
	ErrNodeGoingAway = errors.New("node is going away")
	// ErrIsolatedNodeFound is returned by [Network.Start], in a [NodeError], when a node has no links, see [IgnoreIsolatedNodes].
	ErrIsolatedNodeFound = errors.New("isolated node found")
	// ErrNodeFunctionMissing is returned when a node is added without a function.
	ErrNodeFunctionMissing = errors.New("node function missing")
	// ErrTooManyNodeFunction is returned when a node is added with more than one function.
	ErrTooManyNodeFunction = errors.New("too many node functions")
)

// Errors of links.
var (
	// ErrLinkNotFound is returned when the nodes are not connected.
	ErrLinkNotFound = errors.New("link not found")
	// ErrLinkAlreadyExists is returned when the nodes are already connected.
	ErrLinkAlreadyExists = errors.New("link already exists")
	// ErrBadLinkSize is returned when the size of a link is negative, see [Size].
	ErrBadLinkSize = errors.New("link size must not be negative")
	// ErrCyclesNotAllowed is returned when a link would close a cycle, see [PreventCycles].
	ErrCyclesNotAllowed = errors.New("cycles not allowed")
	// ErrLinkAlreadyPaused is returned when a paused link is paused again.
	ErrLinkAlreadyPaused = errors.New("link already paused")
)

// NodeError is returned by [Network.Start] when a node fails. It tells which node it was.
// Use [errors.As] to get the key of the node, and [errors.Is] to check for the error returned by its function.
type NodeError struct {
	Node string // key of the node
	Err  error
}

func (e *NodeError) Error() string {
	return fmt.Sprintf("%s: %v", e.Node, e.Err)
}

func (e *NodeError) Unwrap() error {
	return e.Err
}
