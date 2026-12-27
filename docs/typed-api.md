# Typed API

Status: proposal, not implemented.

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
- Go 1.22 remains the oldest supported version.

Not a goal: making the Network faster. See [Cost](#cost).

## Core

A new package, `github.com/lnashier/glow/typed`, on top of the current one.

```go
net := glow.New()

lines, err := typed.AddSource(net, "lines", func(ctx context.Context, emit func(string)) error { ... })
words, err := typed.AddNode(net, "words", func(ctx context.Context, line string, emit func(Word)) error { ... })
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
	sends(T)
}

type Receiver[T any] interface {
	Key() string
	receives(T)
}

func Connect[T any](net *glow.Network, from Sender[T], to Receiver[T], opt ...glow.LinkOpt) error
```

`sends` and `receives` are never called, they only carry the type. Types are inferred, so they are rarely written out.
A mistake is reported by the compiler:

```
typed.Connect(net, lines, total)
type typed.Sink[int] of total does not match inferred type typed.Receiver[string]
```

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

`flow.Sequential` can't carry types: in Go 1.22 a method can't introduce a new type, and `Map` needs one for its output.
The typed version uses functions, and each Step returns a `Stream` of its type:

```go
p := pipe.New()
lines := pipe.Read(p, readLines)                       // Stream[string]
words := pipe.Map(lines, tokenize, pipe.Replicas(4))   // Stream[Word]
long := pipe.Filter(words, isLong)                     // Stream[Word]
total := pipe.Count(long)                              // *Result[int]

if err := p.Run(ctx); err != nil {
	return err
}
fmt.Println(total.Value())
```

- A `Stream` can be used more than once to branch, and `pipe.Merge(a, b)` joins streams of the same type. This covers
  what `flow.Plan` does today with keys and `Connection`, without unknown keys.
- Results are values, not callbacks. They are available only after a complete run.
- `Run` returns the error, so it can't be missed at the end of a chain.

Go 1.27 allows methods to introduce new types. They can be added in a file with a `//go:build go1.27` constraint, without
raising the version for everyone else:

```go
total := pipe.Read(p, readLines).Map(tokenize).Filter(isLong).Count()
```

## Cost

Measured with a prototype: three Nodes, 32-byte data, buffered Links, Go 1.27, Apple silicon.

|                                             | per data point | allocations |
|---------------------------------------------|----------------|-------------|
| current API                                 | ~815 ns        | 36          |
| typed, on top of the current API            | ~810 ns        | 37          |
| either, without building unused log messages | ~600 ns        | 3 to 4      |
| plain typed channels, no Network            | ~75 ns         | 0           |

- Types on top of the current API are practically free.
- Most allocations come from log messages that are built even when `Verbose` is off. That is worth fixing on its own.
- The rest is mostly the price of passing data between goroutines more than once per Node. Typed channels inside the
  Network would remove the last few allocations, but need a rewrite of the core.

## Alternatives

- **Make `Network` generic** (`Network[T]`): simple, but all the Nodes would have to share one type.
- **Rewrite the core with typed channels:** the fastest, but `DOT`, tallies, distributors and sessions need to handle Nodes
  of different types together anyway. It can be done later without changing the API proposed here.
- **Replace the current API:** cleaner, but breaks every user for no gain.

## Plan

1. Skip building log messages when `Verbose` is off.
2. `typed`: Nodes and `Connect`, with tests and one of the examples rewritten.
3. `pipe`: `Read`, `Map`, `Filter`, `Peek`, `Merge`, `Collect`, `Count`, `Capture`.
4. Methods for Go 1.27.
5. Make the typed API the first thing in the README. Keep `flow` for existing users.

## Open questions

1. **Package names.** `typed` and `pipe` are placeholders. Proposed: keep `typed`, as it says what is different.
2. **Handling errors while building.** Returning an error from every call is regular Go but verbose. The alternative is to
   collect them and return all from `Start`. Proposed: return them in `typed`, collect them in `pipe`.
3. **Should `emit` report that the Network is stopping?** Today it silently does nothing, and a seed that doesn't check its
   context keeps running. `emit` could return `false` instead. Proposed: yes, this is the time to change it.
4. **A simpler function for one-to-one Nodes**, like `BasicFunc`: `func(ctx, In) (Out, error)`. Proposed: yes, as
   `typed.AddFunc`, since most Nodes are like that.
