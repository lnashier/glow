# Typed API

Status: packages `typed` and `pipe` are implemented.

## Problem

Data moves through the Network as `any`. Every Node Function starts with a type assertion, and connecting two Nodes that
don't agree on the type is found out only when data arrives, as a panic:

```go
glow.BasicFunc(func(ctx context.Context, in1 any) (any, error) {
	in := in1.(int) // panics if the upstream Node sends anything else
	...
})
```

In a large Network, built by more than one team, this is the most likely mistake and the hardest one to trace.

## Goals

- Connecting Nodes of different types doesn't compile.
- Node Functions receive and emit their own types, without assertions.
- The current API keeps working, and both can be used in the same Network.

Not a goal: making the Network faster. See [Cost](#cost).

## Core

Package `github.com/lnashier/glow/typed`, on top of the current one.

```go
net := glow.New()

lines, err := typed.AddSource(net, "lines", func(ctx context.Context, emit typed.Emit[string]) error { ... })
words, err := typed.AddNode(net, "words", func(ctx context.Context, line string, emit typed.Emit[Word]) error { ... })
store, err := typed.AddSink(net, "store", func(ctx context.Context, w Word) error { ... })

err = typed.Connect(net, lines, words)
err = typed.Connect(net, words, store, glow.Size(100))

err = net.Start(ctx)
```

There is one kind of Node for each role, so a Node can't be connected the wrong way around either:

| Type            | Receives | Emits | Role                |
|-----------------|----------|-------|---------------------|
| `Source[Out]`   |          | `Out` | seed-node           |
| `Node[In, Out]` | `In`     | `Out` | transit-node        |
| `Sink[In]`      | `In`     |       | terminal-node       |

```go
type Sender[T any] interface {
	Key() string
	network() *glow.Network
	sends(T)
}

type Receiver[T any] interface {
	Key() string
	network() *glow.Network
	receives(T)
}

func Connect[T any](net *glow.Network, from Sender[T], to Receiver[T], opt ...glow.LinkOpt) error
```

`sends` and `receives` are never called, they only carry the type. `network` lets `Connect` reject a Node of another
Network, where the same key could belong to a different type. Types are inferred, so they are rarely written out.
A mistake is reported by the compiler:

```
in call to typed.Connect, type typed.Sink[int] of total does not match inferred type typed.Receiver[string]
```

`typed.AddFunc` adds a Node that sends exactly one data point for each one it receives: `func(ctx, In) (Out, error)`.

`emit` returns `false` when the Node is told to stop, so a seed-node doesn't have to check its context. Data passed to
that last call is still sent when the Network has a grace period.

`Connect` is the only new way to add a Link. Existing options (`Distributor`, `Size`) and everything else on the Network
(pause, remove, sessions, `DOT`) work the same, using `Key()` where a key is needed.

### Mixing with the current API

Typed Nodes are regular Nodes, so `net.AddLink` can connect them to untyped ones. The compiler can't check those Links.
Data of a wrong type makes the Node fail with `typed.ErrType` instead of a panic:

```
unexpected data type: store received int, want string
```

### Nil

A `nil` of an interface type loses its type when it is stored in `any`. A Node receiving an interface type gets it
back as `nil`. For all other types it is a wrong type.

## Flow

Pipelines of `flow` carry data as `any` too. In the typed version each Step returns a `Stream` of its type:

```go
p := pipe.New()
total := pipe.Read(p, readLines).    // Stream[string]
	Map(tokenize, pipe.Replicas(4)). // Stream[Word]
	Filter(isLong).                  // Stream[Word]
	Count()                          // *Result[int]

if err := p.Run(ctx); err != nil {
	return err
}
fmt.Println(total.Value())
```

`Map` changes the type of the `Stream`, which a method can do since Go 1.27.

- A `Stream` can be used more than once to branch, and `pipe.Merge(a, b)` joins streams of the same type. This covers
  what `flow.Plan` does today with keys and `Connection`, without unknown keys.
- Results are values, not callbacks. They are available only after a complete run.
- `Run` returns the error, so it can't be missed at the end of a chain.

## Cost

Three Nodes, 32-byte data, buffered Links, Go 1.27, Apple M1 Max.

|                                  | per data point | allocations |
|----------------------------------|----------------|-------------|
| current API                      | ~570 ns        | 3           |
| typed                            | ~610 ns        | 4           |
| plain typed channels, no Network | ~90 ns         | 0           |

Typed Nodes add about 40 ns to three Nodes. The rest is the price of the Network itself, mostly of passing data between
goroutines more than once per Node. Typed channels inside the Network would help, but need a rewrite of the core.

## Alternatives

- **Make `Network` generic** (`Network[T]`): simple, but all the Nodes would have to share one type.
- **Rewrite the core with typed channels:** the fastest, but `DOT`, tallies, distributors and sessions need to handle Nodes
  of different types together anyway. It can be done later without changing the API proposed here.
- **Replace the current API:** cleaner, but breaks every user for no gain.

## Plan

- [x] Skip building log messages when they are not logged.
- [x] `typed`: Nodes and `Connect`, with tests and an [example](../examples/typedwordcount).
- [x] `pipe`: `Read`, `Map`, `Filter`, `Peek`, `Merge`, `Collect`, `Count`, `Capture`, with tests and an
  [example](../examples/pipewordcount).
- [x] Make the typed API the first thing in the README. Package `flow` is
  deprecated, see [the guide](migrating-from-flow.md).

## Decisions

1. **Handling errors while building.** `typed` returns them from every call, as it is regular Go. `pipe` collects them and
   returns all from `Run`, as a chain has no place for them.
2. **`emit` reports that the Node is told to stop.** The current API does nothing silently, and a seed that doesn't check
   its context keeps running.
3. **A simpler function for one-to-one Nodes**, `typed.AddFunc`, since most Nodes are like that.
4. **Replicas in `pipe` always share data.** In `flow`, the upstream step has to be a `Distributor`, otherwise every
   replica processes all the data. When a Stream is used by more than one step, `pipe` adds a Node that shares the data.
5. **`Replicas(n)` in `pipe` is a limit.** Functions of a step are called at most `n` at a time, one by default, no matter
   how many upstream replicas there are. In `flow`, they are called concurrently for each upstream replica.
6. **An unused Stream is an error** in `pipe`, as its data would be dropped silently.
