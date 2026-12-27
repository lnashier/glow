// Package typed adds type-safe nodes to a [glow.Network].
//
// Node functions receive and emit their own types, and connecting nodes that don't fit is a compile error:
//
//	lines, err := typed.AddSource(net, "lines", readLines)   // Source[string]
//	words, err := typed.AddNode(net, "words", splitWords)    // Node[string, Word]
//	store, err := typed.AddSink(net, "store", saveWord)      // Sink[Word]
//
//	err = typed.Connect(net, lines, words)
//	err = typed.Connect(net, words, store)
//	err = typed.Connect(net, lines, store) // doesn't compile
//
// Typed nodes are regular nodes. Use their keys for everything else, such as pausing links.
//
// To build a pipeline, use package [github.com/lnashier/glow/pipe] instead.
package typed

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/lnashier/glow"
)

// ErrType is returned by [glow.Network.Start] when a node receives data of the wrong type.
// This happens only to nodes connected with [glow.Network.AddLink], which can't check types.
var ErrType = errors.New("unexpected data type")

// Emit sends an item to the connected nodes. It returns false when the function should stop emitting and return.
//
// Don't call it after the function of the node has returned, the item may be dropped. Wait for the goroutines that the
// function has started.
type Emit[T any] = func(T) bool

// Sender is a node that sends items of type T: a [Source] or a [Node].
type Sender[T any] interface {
	Key() string
	network() *glow.Network
	sends(T)
}

// Receiver is a node that receives items of type T: a [Node] or a [Sink].
type Receiver[T any] interface {
	Key() string
	network() *glow.Network
	receives(T)
}

// ref identifies a node in its network.
type ref struct {
	net *glow.Network
	key string
}

// Key returns the key of the node.
func (r ref) Key() string {
	return r.key
}

func (r ref) network() *glow.Network {
	return r.net
}

// Source is a seed node. It only sends items.
type Source[Out any] struct {
	ref
}

func (Source[Out]) sends(Out) {}

// Node is a transit node. It receives and sends items.
type Node[In, Out any] struct {
	ref
}

func (Node[In, Out]) receives(In) {}
func (Node[In, Out]) sends(Out)   {}

// Sink is a terminal node. It only receives items.
type Sink[In any] struct {
	ref
}

func (Sink[In]) receives(In) {}

// AddSource adds a node that produces items. f is called once, and the node is done when f returns.
// f must return when emit returns false or its context is done, otherwise the network can't stop.
func AddSource[Out any](net *glow.Network, key string, f func(ctx context.Context, emit Emit[Out]) error, opt ...glow.NodeOpt) (Source[Out], error) {
	if f == nil {
		return Source[Out]{}, glow.ErrNodeFunctionMissing
	}
	r, err := add(net, key, func(ctx context.Context, _ any, emit func(any)) error {
		return f(ctx, emitter[Out](ctx, emit))
	}, opt)
	return Source[Out]{r}, err
}

// AddNode adds a node that emits zero or more items for each item it receives.
func AddNode[In, Out any](net *glow.Network, key string, f func(ctx context.Context, in In, emit Emit[Out]) error, opt ...glow.NodeOpt) (Node[In, Out], error) {
	if f == nil {
		return Node[In, Out]{}, glow.ErrNodeFunctionMissing
	}
	cast := caster[In](key)
	r, err := add(net, key, func(ctx context.Context, data any, emit func(any)) error {
		in, err := cast(data)
		if err != nil {
			return err
		}
		return f(ctx, in, emitter[Out](ctx, emit))
	}, opt)
	return Node[In, Out]{r}, err
}

// AddFunc adds a node that returns exactly one item for each item it receives.
func AddFunc[In, Out any](net *glow.Network, key string, f func(ctx context.Context, in In) (Out, error), opt ...glow.NodeOpt) (Node[In, Out], error) {
	if f == nil {
		return Node[In, Out]{}, glow.ErrNodeFunctionMissing
	}
	return AddNode(net, key, func(ctx context.Context, in In, emit Emit[Out]) error {
		out, err := f(ctx, in)
		if err != nil {
			return err
		}
		emit(out)
		return nil
	}, opt...)
}

// AddSink adds a node that consumes items.
func AddSink[In any](net *glow.Network, key string, f func(ctx context.Context, in In) error, opt ...glow.NodeOpt) (Sink[In], error) {
	if f == nil {
		return Sink[In]{}, glow.ErrNodeFunctionMissing
	}
	cast := caster[In](key)
	r, err := add(net, key, func(ctx context.Context, data any, _ func(any)) error {
		in, err := cast(data)
		if err != nil {
			return err
		}
		return f(ctx, in)
	}, opt)
	return Sink[In]{r}, err
}

// Connect links two nodes. The receiver must accept the type of the sender.
// It returns [glow.ErrNodeNotFound] if a node belongs to another network. See [glow.Network.AddLink] for other errors.
func Connect[T any](net *glow.Network, from Sender[T], to Receiver[T], opt ...glow.LinkOpt) error {
	if from.network() != net || to.network() != net {
		return glow.ErrNodeNotFound
	}
	return net.AddLink(from.Key(), to.Key(), opt...)
}

func add(net *glow.Network, key string, f func(context.Context, any, func(any)) error, opt []glow.NodeOpt) (ref, error) {
	opts := make([]glow.NodeOpt, 0, len(opt)+2)
	opts = append(opts, opt...)
	// The key and the function are not optional, so they go last
	opts = append(opts, glow.Key(key), glow.EmitFunc(f))
	if _, err := net.AddNode(opts...); err != nil {
		return ref{}, err
	}
	return ref{net: net, key: key}, nil
}

func emitter[T any](ctx context.Context, emit func(any)) Emit[T] {
	return func(data T) bool {
		emit(data)
		return ctx.Err() == nil
	}
}

// caster returns a function that turns data back into its type.
func caster[T any](key string) func(any) (T, error) {
	want := reflect.TypeFor[T]()
	return func(data any) (T, error) {
		t, ok := data.(T)
		// nil of an interface type has no type once it is stored in any
		if ok || data == nil && want.Kind() == reflect.Interface {
			return t, nil
		}
		return t, fmt.Errorf("%w: %s received %T, want %s", ErrType, key, data, want)
	}
}
