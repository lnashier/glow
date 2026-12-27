# Typed nodes

In package `glow`, data travels as `any`. A node function starts with a type assertion, and connecting two nodes that disagree
on the type fails only when data arrives. Package `typed` moves that check to the compiler.

If you are building a pipeline, use package [`pipe`](https://pkg.go.dev/github.com/lnashier/glow/pipe) instead. It is built on typed nodes and needs less code.

## Build a network

```go
net := glow.New()

lines, err := typed.AddSource(net, "lines", func(ctx context.Context, emit typed.Emit[string]) error { ... })
words, err := typed.AddNode(net, "words", func(ctx context.Context, line string, emit typed.Emit[Word]) error { ... })
store, err := typed.AddSink(net, "store", func(ctx context.Context, w Word) error { ... })

err = typed.Connect(net, lines, words)
err = typed.Connect(net, words, store, glow.Size(100))

err = net.Start(ctx)
```

There is one type for each role, so you can't connect a node the wrong way around either:

| Add it with          | Type            | Receives | Emits |
|----------------------|-----------------|----------|-------|
| `AddSource`          | `Source[Out]`   |          | `Out` |
| `AddNode`, `AddFunc` | `Node[In, Out]` | `In`     | `Out` |
| `AddSink`            | `Sink[In]`      | `In`     |       |

`AddFunc` is the short form of `AddNode` for functions that return exactly one item: `func(ctx, In) (Out, error)`.

Types are inferred, so you rarely write them out. Connecting nodes that don't fit is a compile error:

```
in call to typed.Connect, type typed.Sink[int] of total does not match inferred type typed.Receiver[string]
```

`emit` returns false when the node is told to stop. A source should return then.

## Mix with untyped nodes

A typed node is a regular node of the network. Options such as `glow.Distributor` work the same, and so does everything that
takes a key: pass `node.Key()`.

`net.AddLink` can connect typed and untyped nodes, but the compiler can't check such a link. If data of the wrong type
arrives, the node fails with `typed.ErrType` instead of a panic:

```
store: unexpected data type: received int, want string
```

A nil is accepted only by a node that receives an interface type. For any other type, it is the wrong type.

## Cost

Three nodes, 32 bytes of data, buffered links, Go 1.27, Apple M1 Max:

|                                  | Per item | Allocations |
|----------------------------------|----------|-------------|
| Untyped nodes                    | ~570 ns  | 3           |
| Typed nodes                      | ~610 ns  | 4           |
| Plain typed channels, no network | ~90 ns   | 0           |

## Design notes

- **`typed` is a layer on top of the network,** so typed and untyped nodes can share one, and existing code keeps working.
- **We didn't make `Network` generic,** because all of its nodes would have to share one type.
- **We didn't rewrite the core with typed channels.** It would be faster, but drawing, counting and distributing have to handle
  nodes of different types together anyway. It can still be done without changing this API.
- **`typed` returns errors from every call; `pipe` returns them all from `Run`,** because a chain of calls has no place for
  them.
- **Replicas in `pipe` always share the data,** and `Replicas(n)` is a limit: a step makes at most `n` calls at a time, no
  matter how many replicas come before it.
- **An unused stream in `pipe` is an error,** because its data would be dropped silently.
