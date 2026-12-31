# Changelog

## v0.6.0 (unreleased)

### Added

For queues that you bring, see [the guide](docs/queues.md#bring-your-own-queue). Both are optional, and queues that don't use them work as
before:

- `PublishError` tells which messages of a call to `Publish` were not stored. `Through` acknowledges the others, and publishes only these
  again. Before, one failed message made copies of the whole group, up to 1000 messages.
- `Delivery.Context` tells that the source has taken an item back, for example because its lease has ended. Glow stops working on it.
  `StepStats.Lost` counts these items, and the dashboard shows them.
- `queuetest.RunKeyed` also releases the first message of a key while others are in progress. A queue that then gives the key to another
  process passed the tests most of the time before. It also accepts queues that give each process a part of the messages, such as the
  partitions of a log, and queues that take a few seconds to let a process join.
- An example with Amazon SQS, `sqs`. Its adapter works with standard and FIFO queues.
- An example with Kafka, `kafka`. Its adapter acknowledges each message by itself, and only a few are done again after a crash.
- The guide explains how to write an adapter for [queues that store a position](docs/queues.md#queues-that-store-a-position), such as Kafka.

The dashboard, and more about networks:

- Package `dashboard` shows a pipeline on a web page while it runs: how the steps are connected, how fast they are, what fails, and
  which step is the slowest. See [the guide](docs/dashboard.md).
- The page fades the steps that run in another process, see `RunParts`, and can hide them.
- `dashboard.Link` adds a link to another page, for example to the one of another process.
- `dashboard.Monitor` does the same for networks made with `glow` or `typed`, also with cycles.
- `Pipeline.Edges` returns how the steps are connected.
- `LinkOf` tells a node function and a middleware which link an item came from.
- `Link.Paused` and `Node.Distributor`.
- An example with a cycle, `crawler`. All examples can show the dashboard.

## v0.5.0 (2026-12-28)

This release is about services that run all the time. A pipeline can read from a queue without losing an item in a crash, share
the work between several machines, group items into batches, and limit how often it calls an API.

### Before upgrading

Pipelines made with `pipe`, and networks made with `typed` or `glow`, need few changes or none. Upgrade, and let the compiler
find the first group:

```shell
go get github.com/lnashier/glow@v0.5.0
go build ./...
```

**If it doesn't compile:**

| You use                                  | What to do                                                                                  |
|------------------------------------------|---------------------------------------------------------------------------------------------|
| `flow`, `flow/plug`                      | They are removed, earlier than v0.4.0 announced. Use `pipe` or `typed`, see [the guide](docs/migrating-from-flow.md). You can move one pipeline at a time while you stay on v0.4.0. |
| `help.Draw(net, name)`                   | Call `net.Draw(name)`. Package `help` is removed.                                           |
| `pipe.ErrBadReplicas`, `pipe.ErrBadRetry` | Use `pipe.ErrBadOption`, one error for every step that is set up in a way that can't work. The text tells which step it is, and what is wrong. |
| `ErrNetworkNeedPurging`                  | Remove it. Nothing has returned it since v0.4.0.                                            |

**What compiles, but works differently:**

- **Errors of nodes are wrapped in `NodeError`.** `Start` used to return the error of the node function as it was. Search for
  `==` with errors, and use `errors.Is` instead. The text begins with the key of the node now. `pipe` has always done that.
- **`Start` and `Run` return `ErrGraceExceeded` when the grace period runs out** and data was dropped. They used to return
  nil, so nobody could tell. Networks with cycles usually take the whole grace period to stop, so expect this error there.
- **`Count` and `Collect` have no results when the grace period runs out**, because `Run` returns an error. They used to have
  partial ones.
- **Errors caused by stopping are ignored.** When a run is cut short, a function may return an error only because its context
  is done, such as `signal: killed`. `Start` and `Run` now return nil after `Stop`, or the context error, instead.
- **Changing a running network returns `ErrNetworkRunning`.** `AddNode`, `AddLink`, `PauseLink` and the others used to wait
  until the network stopped, and blocked forever when a node function called them. Call them after `Start` has returned, not
  right after `Stop`.
- **Removed links are not listed anymore.** `Links`, `Ingress` and `Egress` used to include them until `Purge`. `DOT` still
  draws them.

### Added

Don't lose items, see [the guide](docs/acknowledgements.md):

- `pipe.Consume` reads from a `Source` that has to know when an item is done, such as a queue. An item is acknowledged after
  everything made from it is done, so none is lost in a crash. `Redeliver` gives items back, `DeliveryOf` returns an ID to
  make inserts safe to repeat, and `MaxDeliveries` sets aside items that crash the process again and again. With `Uncounted`,
  items given back during an outage don't count for that.
- `pipe.Queue` is a source that messages can be published to. `Decode` turns messages back into items, and `Through` saves
  items in a queue in the middle of a pipeline.
- Package `diskqueue` keeps a queue on the local disk, and `memqueue` in memory, for tests. To
  [bring your own](docs/queues.md), write two methods, and check them with package `queuetest`.
- An [example](examples/postgres/README.md) that keeps its queues and its data in PostgreSQL. You can copy its queue.

Share the work between machines, see [the guide](docs/shared-queue.md):

- `Pipeline.RunParts` runs only some parts of a pipeline, so that one pipeline can be spread over several machines.
- `pipe.PartitionBy` keeps items with the same key in one process at a time, for full batches and to work on a customer in one
  place only. The queue has to be a `KeyedQueue`, and `queuetest.RunKeyed` has tests for that.
- `pipe.RateLimiter` limits calls with a limiter that you bring, for example one that several machines share. Package
  `limitertest` has tests for it.
- `pipe.Versions` lets old and new versions of a program share a queue. `HeadersOf` and `Headers` carry data such as a trace
  from one queue to the next, and `NewMessage` makes a message to publish from your own function.

The interfaces for your own queue or limiter may still change before v1.0.

More for pipelines:

- `pipe.Batch` groups items by count and time, and `pipe.BatchBy` does the same for each key. See
  [the guide](docs/batching.md).
- `pipe.Rate` limits how many calls a step makes in a period of time. See [the guide](docs/rate-limiting.md).
- `Pipeline.Stats` reports what each step has done: items in and out, retries, failures, late items, and where its time went.
  See [the guide](docs/metrics.md).
- `Take` passes on the first items and ends the input, so a pipeline can use only a part of endless input.
- `pipe.Buffer` lets items wait in front of a step that is slow now and then.
- `pipe.MergeAs` is `Merge` with a key for errors, metrics and drawings.
- `Result.Get` tells a result that is zero apart from no result.

For pipelines and networks:

- `StopOnDone` stops gracefully when the context passed to `Start` or `Run` is done.
- `NodeError` tells which node has failed.
- `Network.Draw` saves a drawing of the network to a file.
- `StreamFunc` is a node function that is called once and reads the data itself.

### Fixed

- Changing a network from inside a node function blocked forever.
- Emitting after a node function has returned could crash the process. The late data is dropped now.
- With `pipe.Retry`, an item emitted late by a failed attempt could end up in the result of the next one.
- `pipe.TryMap`, and `Map` with `Retry`, could lose items when the function emitted from several goroutines.
- `pipe` could lose an item that was still being sent when the function returned.
- `pipe.Merge` failed when it got the same stream more than once. The items are sent once for each time.
- Removed links counted in `Seeds` and `Terminals`, and kept `RemoveNode` from removing a node, until `Purge` was called.
- `Size` was ignored for all but the first link of a distributor. The largest size counts now.
- `AddLink` panicked on a negative `Size`. It returns `ErrBadLinkSize` now.
- Pipelines with replicas could hang in tests that use `testing/synctest`.

### Improved

- Passing data takes about half the time in networks, and about a sixth less in pipelines. Nodes send data without the help
  of another goroutine, unless they are part of a cycle.

## v0.4.0 (2026-12-26)

This release makes Sequential flows and Distributor Mode work again, both were broken in v0.3.0. It also defines how a
Session ends, and adds type-safe Nodes and pipelines.

### Before upgrading

- **Go 1.27 or later is required.**
- **`Network.Start` returns the context error** when the context passed to it is done before the Network. It used to return
  `nil`. It still returns `nil` after `Network.Stop`.
- **`StopGracetime` lets data in progress finish.** Seed-nodes are told to stop first, through their context.
  `Network.Stop` returns as soon as data is processed, or when the grace period is over. It used to wait for the whole
  grace period while seed-nodes kept producing. Don't wait for `Stop` inside a Node Function, use `go net.Stop()`.
- **`ErrNodeGoingAway` makes the whole Node leave**, not only the Link that data came from. Its outgoing Links are closed.
  Data still sent to it is dropped, or taken over by the other Nodes in Distributor Mode.
- **A Node with all of its ingress Links paused stays idle.** It used to run as a seed-node and was called with `nil`.
  Paused Links don't cause `ErrIsolatedNodeFound` anymore.
- **`Network.Stop` before the first `Start` is remembered**, and that `Start` returns right away.
- **`flow`: `Count` and `Collect` don't report partial results** when the run fails or its context is done.
- **`plug.StepReadFile` returns `io.ErrUnexpectedEOF`** in exact mode when the last read is short, instead of data filled
  with zeros. It returns `plug.ErrBadLen` when the length is less than one.
- `Verbose` prints messages in the text format of `log/slog`.

### Added

- Package `typed`: Nodes with typed functions. Connecting Nodes of different types doesn't compile.
- Package `pipe`: type-safe pipelines with chained steps, branches, merging and replicas. Steps can retry with a
  delay, and return the data that could not be processed as a separate Stream.
- `Logger` option to send logs to a `slog.Logger`.
- `Middleware` option to wrap the functions of all the Nodes, for metrics, tracing and logging.
- `Link.From` and `Link.To`.
- A removed Link can be added back without purging the Network.
- `help.Draw` and `Draw` of `flow` create missing directories.
- Tests, and a script to run all the examples. Both run on every push.

### Fixed

- `flow.Sequential` always failed with `connecting to unknown`.
- Distributor Mode panicked with `close of closed channel` when the Network was shutting down, and sent data to only one
  Node after a restart.
- The Network never finished when a transit-node or terminal-node returned `ErrNodeGoingAway`.
- `plug.StepReadFile` never returned.
- `Keys`, `Seeds` and `Terminals` could deadlock when the Network was modified at the same time.
- Data races in `Uptime`, `Tally`, `DOT` and `Stop` while the Network is running.
- Concurrent calls of `AddLink` could add the same Link twice, or make a cycle despite `PreventCycles`.
- Removed Links were counted as a part of a cycle.
- A second run of a `flow` Plan included results of the first one, and a failed run prevented the next one.
- A failed `Draw` prevented the `flow` Plan from running.
- Quotes and backslashes in Node keys made invalid DOT.

### Improved

- Log messages are not built unless they are logged. Passing data takes about a third less time, and 1 allocation
  instead of 34 in a Network of three Nodes.

### Deprecated

- Packages `flow` and `flow/plug`. Use `pipe` for pipelines, and `typed` for networks with cycles. They will be removed
  in v1.0, see [the guide](docs/migrating-from-flow.md).
- `ErrNetworkNeedPurging` is not returned anymore.
