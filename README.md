# 🌟Computational Framework

[![GoDoc](https://pkg.go.dev/badge/github.com/lnashier/glow)](https://pkg.go.dev/github.com/lnashier/glow)
[![CI](https://github.com/lnashier/glow/actions/workflows/ci.yml/badge.svg)](https://github.com/lnashier/glow/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/lnashier/glow)](https://goreportcard.com/report/github.com/lnashier/glow)

The `glow` is an idiomatic general purpose computational framework.

## Installation

Simply add the following import to your code, and then `go [build|run|test]` will automatically fetch the necessary
dependencies:

```
import "github.com/lnashier/glow"
```

Go 1.27 or later is required.

## Examples

[Examples](examples)

## Pipelines

Package [pipe](pipe) builds type-safe pipelines. Each step returns a Stream of its own type, so steps that don't fit
together don't compile.

```go
p := pipe.New()

words := pipe.Read(p, func(ctx context.Context, emit pipe.Emit[string]) error {
	for _, line := range []string{"a bb", "ccc dd e"} {
		if !emit(line) {
			return nil // told to stop
		}
	}
	return nil
}).Map(func(ctx context.Context, line string, emit pipe.Emit[string]) error {
	for word := range strings.FieldsSeq(line) {
		emit(word)
	}
	return nil
}, pipe.Replicas(4)) // four lines at a time

// A Stream can be used more than once
total := words.Count()
long := words.Filter(func(word string) bool { return len(word) > 1 }).Collect()

if err := p.Run(context.Background()); err != nil {
	return err
}
fmt.Println(total.Value(), long.Value())
```

The function of a step is called for one data point at a time. A step with `Replicas(n)` processes up to `n` data points
at the same time. Data is shared between the replicas, so there is no need to set Distributor Mode.

### Errors

By default, an error returned by a step ends the run. `Retry` calls the function again, and `TryMap` and `TryCapture`
return the data that could not be processed as another Stream:

```go
enriched, failed := pipe.TryMap(orders, enrich,
	pipe.Replicas(8),
	pipe.Retry(5, pipe.Exponential(100*time.Millisecond, 10*time.Second)),
)
enriched.Capture(store)
failed.Capture(func(ctx context.Context, f pipe.Failed[Order]) error {
	return reject(ctx, f.Item, f.Err)
})
```

Errors wrapped with `pipe.Permanent` are not retried. See [error handling](docs/error-handling.md) for details, and
[an example](examples/enrich) with an unreliable API.

### Batches

`Batch` groups data, for example to store many rows with one call. A batch is sent when it is full, when its first data
point has waited long enough, or when there is no more input:

```go
pipe.Batch(rows, 100, time.Second).Capture(insertAll)
```

`BatchBy` makes a separate batch for each key, for example for each customer. See [batching](docs/batching.md) for
details.

### Rate Limits

`Rate` limits the calls of a step, together for all of its replicas and retries:

```go
ids.Map(getCustomer, pipe.Replicas(8), pipe.Rate(50, time.Second))
```

The same option can be used for more than one step to share the limit. See [rate limiting](docs/rate-limiting.md) for
details.

### Metrics

`Stats` tells what each step has done so far, also while the pipeline is running. It shows which step is slow:

```go
for _, s := range p.Stats() {
	fmt.Println(s.Step, s.In, s.Out, s.Retries, s.Failed, s.Busy, s.Blocked)
}
```

See [metrics](docs/metrics.md) for details.

### Services

With `StopOnDone`, a pipeline stops reading and finishes the data in progress when the process is told to exit:

```go
p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second))
// add steps

ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer cancel()
err := p.Run(ctx) // nil after a signal
```

See [an example of a service](examples/ingest) that reads from a queue, stores batches, and recovers from failures.

### Testing

Pipelines work with the simulated time of `testing/synctest`, so delays, batches and rate limits can be tested without
waiting.

Use the Network directly for anything that is not a pipeline, such as cycles.

Package `flow` is deprecated, see [how to migrate](docs/migrating-from-flow.md).

## Typed Nodes

Package [typed](typed) adds type-safe Nodes. Node Functions receive and emit their own types, and connecting Nodes of
different types doesn't compile.

```go
net := glow.New()

words, err := typed.AddSource(net, "words", func(ctx context.Context, emit typed.Emit[string]) error {
	for _, word := range []string{"a", "bb", "ccc"} {
		if !emit(word) {
			return nil // told to stop
		}
	}
	return nil
})
// handle err

lens, err := typed.AddFunc(net, "lens", func(ctx context.Context, word string) (int, error) {
	return len(word), nil
})
// handle err

show, err := typed.AddSink(net, "show", func(ctx context.Context, n int) error {
	fmt.Println(n)
	return nil
})
// handle err

err = typed.Connect(net, words, lens)
// handle err
err = typed.Connect(net, lens, show)
// handle err

err = net.Start(context.Background())
```

Typed Nodes are regular Nodes, so everything below applies to them too.

## Node Function

Node Function is the basic unit in the `glow` that processes the data.

### Basic Function

Basic Node Function (`BasicFunc`) allows a Node to operate in "push-pull" mode. The Network pushes data to BasicFunc,
and it waits for the function to return with output data, which is then forwarded to connected Node(s).

```
func(ctx context.Context, data any) (any, error)
```

### Emit Function

Emit Node Function (`EmitFunc`) allows a Node to operate in "push-push" mode. The Network pushes data to EmitFunc, and
the function emits zero or more data points back to the Network through the supplied callback emit function. Eventually,
it returns control back to the Network.

```
func(ctx context.Context, data any, emit func(any)) error
```

### Stream Function

Stream Node Function (`StreamFunc`) is called once, and reads all the data coming to the Node on its own. It can keep
data between data points, act on time, and emit when there is no more data. Use it for batching, windows or totals.

```
func(ctx context.Context, in <-chan any, emit func(any)) error
```

### Concurrency

A Node Function is called one at a time for the data coming over the same Link. Calls for different ingress Links run
concurrently, so the function of a Node with more than one ingress Link must be safe for concurrent use.

## Node

A Node is an abstraction over `Node Function` that forms connections among Node Functions, enabling the flow of data
through the `glow` Network.

### Isolated Node

A Node with no links is considered an isolated-node.

### Seed Node

A Node with only egress links is considered a seed-node.

### Transit Node

A Node with both egress and ingress links is considered a transit-node.

### Terminal Node

A Node with only ingress links is considered a terminal-node.

## Link

A Link represents a connection between two Nodes, facilitating data flow from one Node to another.

### Paused Link

A Paused Link temporarily stops the flow of data between Nodes without removing the Link itself from the Network.
A Node stays idle when all of its ingress Links are paused.

### Removed Link

A Removed Link permanently disconnects two Nodes, ceasing all data flow through that Link. The Network may be purged to
physically remove such links.

## Mode

### Broadcaster Mode

In Broadcaster Mode, a Node broadcasts all incoming data to all its outgoing links, ensuring that all downstream Nodes
receive the same data.

### Distributor Mode

In Distributor Mode, a Node distributes incoming data among its outgoing links, balancing the data load across multiple
downstream Nodes.

## Session

A Session represents a single instance of data processing within the Network. It tracks the state and progress of data
as it moves through the Nodes and Links.

### Ending a Session

`Start` blocks until the Session ends:

| Session ends when                     | `Start` returns                               |
|---------------------------------------|-----------------------------------------------|
| all Nodes are done                    | `nil`                                         |
| `Stop` is called                      | `nil`                                         |
| the context passed to `Start` is done | the context error, or `nil` with `StopOnDone` |
| a Node fails                          | the Node error                                |

By default, `Stop` terminates all communications right away. With `StopGracetime`, seed-nodes are told to stop first
through their context, and data already in the Network is processed. If that takes longer than the grace period,
communications are terminated. A Network with cycles usually takes the whole grace period, as data keeps going around.

With `StopOnDone`, the context passed to `Start` does the same as `Stop` when it is done, including the grace period.

If `Stop` is called before the Network has ever been started, the next `Start` returns right away.

### Node Going Away

A Node can leave the Session by returning `ErrNodeGoingAway`. Data still sent to it is dropped, or taken over by the
other Nodes if the sender is in Distributor Mode. The Node is back in the next Session.

## Observability

These options work for `glow.New` and `pipe.New`.

### Logs

`Logger` sends logs to a `slog.Logger`. Nodes starting and stopping are logged with the debug level. Data is logged with
a lower one, `glow.LevelData`, so it doesn't get into the logs by accident. `Verbose` prints everything to stdout.

### Metrics and Tracing

Pipelines have [their own metrics](#metrics). For anything else, `Middleware` wraps the function of every Node:

```go
net := glow.New(glow.Middleware(func(node string, next glow.NodeFunc) glow.NodeFunc {
	return func(ctx context.Context, data any, emit func(any)) error {
		begin := time.Now()
		err := next(ctx, data, emit)
		record(node, time.Since(begin), err)
		return err
	}
}))
```

`Link.Tally` tells how much data has passed over a Link, and can be read while the Network is running.

## Integrity Checks

### Avoid Cycles

This check ensures that the Network remains a Directed Acyclic Graph (DAG), preventing any circular dependencies or
infinite loops.

### Ignore Isolated Nodes

This option allows the Network to continue operating even when there are isolated Nodes, which have no incoming or
outgoing links.
