package glow

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
)

// LevelData is the log level of messages about data passing through the network. They contain the data itself.
// It is lower than [slog.LevelDebug], so data is not logged unless you ask for it.
const LevelData = slog.LevelDebug - 4

// Logger sends the logs of the network to l.
//
// Nodes starting and stopping are logged at [slog.LevelDebug], and data at [LevelData].
// Errors that end the session are not logged, [Network.Start] returns them.
func Logger(l *slog.Logger) NetworkOpt {
	return func(n *Network) {
		if l != nil {
			n.log = l
		}
	}
}

// Verbose prints all logs to stdout, including the data.
func Verbose() NetworkOpt {
	return func(n *Network) {
		n.log = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: LevelData}))
	}
}

// NodeFunc is the common form of all node functions, used by [Middleware].
type NodeFunc = func(ctx context.Context, data any, emit func(any)) error

// Middleware wraps the function of every node, for example to trace, measure or log. The first one is the outermost.
//
// Each mw is called when a node starts, with the key and the function of the node, and returns the function to use instead.
// That function is called for every item, and may be called concurrently, see [Node]. For a seed node with an [EmitFunc] or
// a [BasicFunc], and for any node with a [StreamFunc], it is called once, without data, and returns when the node is done.
//
// The time spent in the function includes waiting in emit until the next nodes take the data.
// [ErrNodeGoingAway] is not a failure, it means that the node leaves the session.
func Middleware(mw ...func(node string, next NodeFunc) NodeFunc) NetworkOpt {
	return func(n *Network) {
		n.middleware = append(n.middleware, mw...)
	}
}

// wrap adds the middleware to the function of the node.
//
// It also replaces errors returned after the run was cut short with errCutShort. They are a result of that, not failures.
func (n *Network) wrap(r *run, node *Node, f NodeFunc) NodeFunc {
	for _, mw := range slices.Backward(n.middleware) {
		f = mw(node.Key(), f)
	}
	return func(ctx context.Context, data any, emit func(any)) error {
		err := f(ctx, data, emit)
		if err == nil || r.ctx.Err() == nil || errors.Is(err, ErrNodeGoingAway) || errors.Is(err, ErrSeedingDone) {
			return err
		}
		n.log.Debug("error after the end is ignored", "node", node.Key(), "err", err)
		return errCutShort
	}
}

// logData logs a message about data. It runs for every item, so it prepares nothing unless the message is logged.
func (n *Network) logData(ctx context.Context, msg string, from, to *Node, data any) {
	if n.log.Enabled(ctx, LevelData) {
		n.log.Log(ctx, LevelData, msg, "from", from.Key(), "to", to.Key(), "data", data)
	}
}
