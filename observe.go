package glow

import (
	"context"
	"log/slog"
	"os"
	"slices"
)

// LevelData is the level of log messages about the data passing through the Network. They contain the data itself.
// It is lower than [slog.LevelDebug], so data is not logged unless it is asked for.
const LevelData = slog.LevelDebug - 4

// Logger makes the Network send logs to the provided logger.
//
// Nodes starting and stopping are logged with [slog.LevelDebug], and data with [LevelData].
// Errors that end the Network are not logged, they are returned from [Network.Start].
func Logger(l *slog.Logger) NetworkOpt {
	return func(n *Network) {
		if l != nil {
			n.log = l
		}
	}
}

// Verbose makes the Network send all logs to stdout, including the data.
func Verbose() NetworkOpt {
	return func(n *Network) {
		n.log = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: LevelData}))
	}
}

// NodeFunc processes incoming data and emits zero or more data points. It has the same form for all nodes.
type NodeFunc = func(ctx context.Context, data any, emit func(any)) error

// Middleware wraps the functions of all the nodes, for example to collect metrics, start tracing spans or log errors.
// It is called with the key and the function of the Node each time the Node starts, and returns the function to be used.
// The first middleware is the outermost one.
//
// The returned function is called for every incoming data point, and may be called concurrently, see [Node].
// For a seed-node, or a Node with [StreamFunc], it is called only once, without data, and returns when the Node is done.
//
// The time spent in the function includes waiting in emit for downstream nodes to accept the data.
// [ErrNodeGoingAway] tells that the Node leaves the Network, it is not a failure.
func Middleware(mw ...func(node string, next NodeFunc) NodeFunc) NetworkOpt {
	return func(n *Network) {
		n.middleware = append(n.middleware, mw...)
	}
}

func (n *Network) wrap(node *Node, f NodeFunc) NodeFunc {
	for _, mw := range slices.Backward(n.middleware) {
		f = mw(node.Key(), f)
	}
	return f
}

// logData logs a message about the data. It is called for all the data in the Network, so nothing is prepared
// for the message unless it is needed.
func (n *Network) logData(ctx context.Context, msg string, from, to *Node, data any) {
	if n.log.Enabled(ctx, LevelData) {
		n.log.Log(ctx, LevelData, msg, "from", from.Key(), "to", to.Key(), "data", data)
	}
}
