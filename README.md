# Glow

[![GoDoc](https://pkg.go.dev/badge/github.com/lnashier/glow)](https://pkg.go.dev/github.com/lnashier/glow)
[![CI](https://github.com/lnashier/glow/actions/workflows/ci.yml/badge.svg)](https://github.com/lnashier/glow/actions/workflows/ci.yml)

Glow is a Go library for building data pipelines that run inside your program. You write the functions; Glow runs them
concurrently, passes data between them, and handles retries, rate limits, batching, crashes and shutdown.

```go
p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second))

orders := pipe.Read(p, receiveOrders)
priced, failed := pipe.TryMap(orders, fetchPrice,
	pipe.Replicas(8),           // 8 calls at a time
	pipe.Rate(50, time.Second), // at most 50 calls per second
	pipe.Retry(5, pipe.Exponential(100*time.Millisecond, 10*time.Second)),
)
pipe.Batch(priced, 100, time.Second).Capture(insertAll)
failed.Capture(reject)

err := p.Run(ctx)
```

## Where Glow shines

- **Queue to database services.** Read messages, call a slow or rate-limited API, write in batches, and finish the work in
  progress before exiting.
- **Imports and exports.** Process a large file or table without loading it into memory, and collect the bad rows instead
  of stopping at the first one.
- **Work that must not get lost.** An item goes back to the queue until everything made from it is done, so a crash loses
  nothing. Several machines can share the work.
- **Work that branches.** Send the same data to several steps, merge the results, and let the compiler check that the types
  fit.
- **Finding the slow part.** Every step reports how long it was busy, waiting, blocked or idle, and a
  [live page](docs/dashboard.md) shows it.

Glow is not a good fit for:

- **A cluster that manages itself.** Glow runs in one process. Several processes can share a queue that you bring, see
  [how](docs/shared-queue.md), but Glow doesn't start, stop or find them.
- **State that must survive a crash.** Glow can keep items safe in a queue, but not what your functions remember between items,
  such as running totals. Keep that in a database.
- **Tight loops over data in memory.** Passing an item to the next step costs up to a microsecond. A plain `for` loop is
  much faster when the work itself takes less than that.

## Install

```shell
go get github.com/lnashier/glow
```

Glow requires Go 1.27 or later, because typed pipelines rely on generic methods. Its only dependency is
`golang.org/x/sync`.

## Quick start

```go
package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/lnashier/glow/pipe"
)

func main() {
	p := pipe.New()

	words := pipe.Read(p, func(_ context.Context, emit pipe.Emit[string]) error {
		for _, line := range []string{"a bb", "ccc dd e"} {
			if !emit(line) {
				return nil // the pipeline is stopping
			}
		}
		return nil
	}).Map(func(_ context.Context, line string, emit pipe.Emit[string]) error {
		for word := range strings.FieldsSeq(line) {
			emit(word)
		}
		return nil
	}, pipe.Replicas(4)) // process 4 lines at a time

	// Use a stream twice to send its data to two steps.
	total := words.Count()
	long := words.Filter(func(word string) bool { return len(word) > 1 }).Count()

	if err := p.Run(context.Background()); err != nil {
		log.Fatal(err)
	}
	fmt.Println(total.Value(), long.Value()) // 5 3
}
```

`Value` returns zero when there is no result, for example after a run that failed. `Get` also tells whether there is one.

`Run` blocks until all the input is processed, a step fails, or the pipeline is stopped. Mistakes made while building the
pipeline, such as a stream that goes nowhere, are returned by `Run` before any data is read.

## Choose a package

| Package          | Use it for                                                                         |
|------------------|------------------------------------------------------------------------------------|
| [`pipe`][pipe]   | Pipelines. Start here.                                                             |
| [`typed`][typed] | Networks that are not pipelines, such as ones with cycles, with type-safe nodes.   |
| `glow`           | The engine under both. Use it directly to build your own abstractions.             |

Package `flow` was removed in v0.5.0, see [how to migrate](docs/migrating-from-flow.md).

[pipe]: https://pkg.go.dev/github.com/lnashier/glow/pipe
[typed]: https://pkg.go.dev/github.com/lnashier/glow/typed

## Pipelines

A pipeline is made of steps. Each step returns a `Stream` of its output type, so steps that don't fit together don't
compile.

| Step                            | What it does                                                               |
|---------------------------------|----------------------------------------------------------------------------|
| `Read`                          | Produces data.                                                             |
| `Consume`                       | Like `Read`, and tells the source when an item is done.                    |
| `Map`, `TryMap`                 | Turns each item into zero or more items of any type.                       |
| `Filter`                        | Keeps the items that match.                                                |
| `Peek`                          | Looks at the items without changing them.                                  |
| `Batch`, `BatchBy`              | Groups items.                                                              |
| `Take`                          | Passes on the first items, then ends the input.                            |
| `Merge`, `MergeAs`              | Joins streams of the same type.                                            |
| `Capture`, `TryCapture`         | Consumes the items.                                                        |
| `MaxDeliveries`                 | Sets aside items that the source has delivered too many times.             |
| `Decode`                        | Turns messages of a queue back into items.                                 |
| `Through`                       | Saves items in a queue, and goes on with what the queue delivers.          |
| `Redeliver`                     | Gives items back to the source of `Consume`, to be delivered again.        |
| `Collect`, `Count`              | Returns all the items, or their number, after the run.                     |

A step processes one item at a time and keeps the order. `Replicas(n)` processes up to `n` items at a time, and the order is
lost.

`Take(n)` also works with input that has no end. Once it has enough items, the steps that only it was waiting for stop, and
other branches go on:

```go
sample := pipe.Read(p, receive).Filter(isLarge).Take(10).Collect()
```

By default, a step hands an item over only when the next one is ready for it. `Buffer(n)` lets up to `n` items wait in front
of a step that is slow now and then.

`Key` names a step in errors, metrics and drawings. `Merge` accepts only streams, so use `MergeAs` to name it.

### Handle errors

By default, an error ends the run. `Retry` tries again, `Permanent` marks an error that is not worth retrying, and `TryMap`
and `TryCapture` return failed items as a stream:

```go
enriched, failed := pipe.TryMap(orders, enrich,
	pipe.Retry(5, pipe.Exponential(100*time.Millisecond, 10*time.Second)),
)
enriched.Capture(store)
failed.Capture(func(ctx context.Context, f pipe.Failed[Order]) error {
	return reject(ctx, f.Item, f.Err)
})
```

See the [error handling guide](docs/error-handling.md).

### Don't lose items

`Consume` reads from a queue that delivers messages again until they are acknowledged. Glow does that once everything made
from a message is done, so a crash loses nothing:

```go
queue, err := diskqueue.Open("/var/lib/orders")
// handle err
orders, unreadable := pipe.Decode(pipe.Consume(p, queue), pipe.JSON[Order]())
unreadable.Capture(reject)

// The database may be down, so the queue delivers these orders again later
unstored := pipe.TryCapture(orders, store)
unstored.Redeliver(pipe.Exponential(time.Second, time.Minute), pipe.Uncounted())
```

`Through` saves the result of an expensive step in a queue, so that a crash doesn't repeat the step.

Glow works with any queue. It comes with [one on the local disk][diskqueue], and [one in memory][memqueue] for tests. To use a
hosted queue, a broker or a database, [bring your own](docs/queues.md): it takes two methods, and there are tests to check them.
There is an example of a [queue in PostgreSQL](examples/postgres/README.md) that you can copy.

[diskqueue]: https://pkg.go.dev/github.com/lnashier/glow/pipe/diskqueue
[memqueue]: https://pkg.go.dev/github.com/lnashier/glow/pipe/memqueue

One pipeline can also be spread over several machines: `Through` cuts it into parts, and `RunParts` runs some of them. With
`Versions`, old and new versions of a program can share a queue, and `HeadersOf` helps to follow an item from one program to
the next. `PartitionBy` keeps items that belong together on one machine. See how to
[run on several machines](docs/shared-queue.md).

An item can be processed more than once. See the [guide to acknowledgements](docs/acknowledgements.md).

### Batch

`Batch` sends a batch when it is full, when its first item has waited long enough, or when the input ends:

```go
pipe.Batch(rows, 100, time.Second).Capture(insertAll)
```

`BatchBy` fills a separate batch for each key, such as a customer or a table. See the [batching guide](docs/batching.md).

### Limit the rate

`Rate` limits the calls of a step, counting all of its replicas and retries:

```go
ids.Map(getCustomer, pipe.Replicas(8), pipe.Rate(50, time.Second))
```

Pass the same option to several steps to share one limit. To share a limit between machines, bring a limiter and use
`RateLimiter`. See the [rate limiting guide](docs/rate-limiting.md).

### Stop gracefully

With `StopOnDone` and `StopGracetime`, a pipeline stops reading when its context is done, then finishes the items in
progress:

```go
p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second))
// add steps

ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
defer cancel()
err := p.Run(ctx) // nil after a signal, or glow.ErrGraceExceeded if 10 seconds were not enough
```

Without these options, a done context ends the run right away, and `Run` returns the context error. `p.Stop()` stops the
pipeline from code.

### Measure

`Stats` reports what each step has done, also while the pipeline is running:

```go
for _, s := range p.Stats() {
	fmt.Println(s.Step, s.In, s.Out, s.Retries, s.Failed, s.Busy, s.Blocked)
}
```

A step that is mostly busy or waiting is the slow one. See the [metrics guide](docs/metrics.md).

### Watch it live

Package `dashboard` shows the running pipeline on a web page, with the speed of each step, what fails, and which step is the
slowest. It takes one line, and there is nothing to install:

```go
mux.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("orders", p)))
```

![The dashboard of the ingest example](docs/images/dashboard.jpg)

A `Monitor` does the same for [networks](docs/dashboard.md#networks). There is no access control, so serve the page on an internal
address. See the [dashboard guide](docs/dashboard.md).

### Test

Pipelines work with [`testing/synctest`](https://pkg.go.dev/testing/synctest), so tests of delays, batches and rate limits
don't have to wait.

### Draw

`p.Draw("network.gv")` saves the pipeline in the DOT format of [Graphviz](https://graphviz.org). Draw it again after a run to
see how much data has passed between the steps.

## Things to know

- **Check what `emit` returns.** It returns false when the pipeline is stopping. A `Read` function that ignores both `emit`
  and its context keeps `Run` from returning, even after the grace period.
- **Don't emit after your function has returned.** Wait for the goroutines you start. Items emitted late are
  dropped, and counted as `Late` in `Stats`.
- **Don't change shared data.** Every step that uses a stream receives the same values, not copies. Copy a slice, map or
  pointer before changing it, including the slices made by `Batch`.
- **The slowest branch sets the pace.** When two steps use the same stream, the faster one waits for the slower one.
  `Buffer` helps with short delays, `Replicas` with a step that is always slow.
- **A panic in your function crashes the program.** Glow doesn't recover from it, because a panic is a bug.
- **Close resources after `Run` returns, not after `Stop` returns.** Functions can still be running when `Stop` returns.
- **Allow enough grace time.** When the grace period runs out, items in progress are dropped, and `Run` returns
  `glow.ErrGraceExceeded`.
- **Don't use `Collect` in a service.** It keeps every item in memory until the run ends.

## Networks

Underneath, a pipeline is a network of nodes connected by links. Build one yourself when you need something that is not a
pipeline: cycles, sharing work between different kinds of nodes, or links that you add and pause by hand.

Package `typed` checks at compile time that connected nodes agree on the type:

```go
net := glow.New()

words, err := typed.AddSource(net, "words", func(_ context.Context, emit typed.Emit[string]) error {
	for _, word := range []string{"a", "bb", "ccc"} {
		if !emit(word) {
			return nil
		}
	}
	return nil
})
// handle err
lens, err := typed.AddFunc(net, "lens", func(_ context.Context, word string) (int, error) {
	return len(word), nil
})
// handle err
show, err := typed.AddSink(net, "show", func(_ context.Context, n int) error {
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

See the [typed nodes guide](docs/typed-api.md).

### Nodes

The links of a node decide its role:

| Role     | Incoming links | Outgoing links | Behavior                                                                           |
|----------|----------------|----------------|------------------------------------------------------------------------------------|
| Seed     | no             | yes            | Produces data.                                                                     |
| Transit  | yes            | yes            | Processes data and passes it on.                                                   |
| Terminal | yes            | no             | Consumes data.                                                                     |
| Isolated | no             | no             | `Start` returns `ErrIsolatedNodeFound`, unless `IgnoreIsolatedNodes` is set.       |

Each node has one function, in one of three forms:

| Form         | Called                | Use it to                                                                       |
|--------------|-----------------------|---------------------------------------------------------------------------------|
| `BasicFunc`  | for each item         | Return exactly one item. Returning nil sends nil, it doesn't skip the item.     |
| `EmitFunc`   | for each item         | Emit zero or more items.                                                        |
| `StreamFunc` | once, reads all items | Keep state between items, act on time, or emit when the input ends.             |

On a seed node, an `EmitFunc` is called once, and a `BasicFunc` is called until it returns `ErrSeedingDone`.

A function is called one at a time for each incoming link, and concurrently for different links. With more than one incoming
link, it must be safe for concurrent use.

A node sends every item to all of its outgoing links. With `Distributor`, each item goes to only one of them, whichever is
ready first.

### Links

`Size(n)` gives a link a buffer of `n` items. All the outgoing links of a distributor share one buffer, which has
the largest size set for any of them.

`PauseLink` and `RemoveLink` turn a link off for the next session. A running network can't be changed: these calls, and the
ones that add nodes and links, return `ErrNetworkRunning` until `Start` has returned.

`PreventCycles` makes `AddLink` return `ErrCyclesNotAllowed` when a link would close a cycle.

### Sessions

A session is one run of the network. `Start` blocks until it ends:

| The session ends when                  | `Start` returns                               |
|----------------------------------------|-----------------------------------------------|
| all nodes are done                     | `nil`                                         |
| `Stop` is called                       | `nil`                                         |
| the grace period runs out after a stop | `ErrGraceExceeded`                            |
| the context passed to `Start` is done  | the context error, or `nil` with `StopOnDone` |
| a node fails                           | a `NodeError` with the key of the node        |

`Stop` ends the session right away. With `StopGracetime`, seed nodes stop first, and the data already in the network is
processed until the grace period runs out. `Start` returns `ErrGraceExceeded` if that happens. A network with a cycle doesn't
end on its own, and usually takes the whole grace period to stop.

The error of a node names it, such as `store: disk is full`. Use `errors.Is` to check for the error that the function has
returned, and `errors.As` with `*glow.NodeError` to get the key of the node.

A node leaves the session by returning `ErrNodeGoingAway`. Data sent to it afterwards goes to the other nodes of the same
distributor, or is dropped. The node is back in the next session.

### Logs and tracing

These options work with both `glow.New` and `pipe.New`:

- `Logger` sends logs to a `slog.Logger`. Nodes starting and stopping are logged at the debug level. Data is logged at
  `glow.LevelData`, which is lower, so it doesn't end up in the logs by accident.
- `Verbose` prints everything to stdout, including the data.
- `Middleware` wraps the function of every node, for tracing or for measuring what `Stats` doesn't cover:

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

## Examples

- [ingest](examples/ingest/README.md): a service that reads from a queue, stores batches, and recovers from failures
- [enrich](examples/enrich/README.md): an import that calls an unreliable API and sets failed orders aside
- [postgres](examples/postgres/README.md): a service with its queues and its data in PostgreSQL, in several processes
- [sqs](examples/sqs/README.md): a service with queues in Amazon SQS, in several processes
- [kafka](examples/kafka/README.md): the same service with queues in Kafka
- [crawler](examples/crawler/README.md): a network with a cycle, which a pipeline can't have
- [parts](examples/parts/README.md): one pipeline, spread over several processes
- [All examples](examples/README.md)

## Compatibility

Glow follows semantic versioning. Until v1.0, a minor release can change the API; the [changelog](CHANGELOG.md) lists what
to look for before upgrading. The interfaces for your own [queue](docs/queues.md) or [limiter](docs/rate-limiting.md) are the
youngest part, and the most likely to change.

## Security

See how to [report a vulnerability](SECURITY.md), and what to know when your data is confidential.

## Contributing

Bug reports, ideas and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md).
