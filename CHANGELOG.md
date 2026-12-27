# Changelog

## v0.5.0 (unreleased)

### Added

- `pipe.Batch` groups data by count and time, and `pipe.BatchBy` does the same for each key.
- `pipe.Rate` limits the calls of a step in a period of time.
- `Pipeline.Stats` tells what each step has done: data received and emitted, retries, failures, and where its time went.
- `StopOnDone` stops with the grace period when the context passed to `Start` or `Run` is done.
- `StreamFunc`, a Node Function that is called once and reads data on its own.

### Fixed

- Pipelines with replicas could hang in tests that use `testing/synctest`.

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
