### Ingest Events

A service that reads usage events from a queue, adds the price for each account, and stores them in a database. It shows
how to use [pipe](https://pkg.go.dev/github.com/lnashier/glow/pipe) in a program that runs all the time:

- **Nothing is lost.** The queue is read with `Consume`, so an event is deleted from it only after it is stored. Otherwise the
  queue delivers it again. `queue` in [backends.go](backends.go) shows how to write such a source.
- **Nothing is stored twice.** Events can be delivered more than once, so the database skips the ones it already has.
- **Batches.** Events of the same account are stored together, up to 50 at a time, without waiting for longer than 200ms.
- **Limits.** The account API is called at most 100 times in 100ms, retries included.
- **Failures.** Calls are retried with a growing delay. If the queue is down, the pipeline is started again after a while.
  Events that still can't be priced or stored go back to the queue, to be delivered again later. Events that can never be
  processed, or were delivered too many times, are stored with the reason.
- **Shutdown.** `Ctrl+C` stops reading from the queue, and lets events in progress finish.
- **Dashboard.** A web page shows the running pipeline, see the [guide](../../docs/dashboard.md).
- **Metrics.** What each step does is served in the format of Prometheus, see [metrics](../../docs/metrics.md).

The queue, the API and the database are kept in memory, so there is nothing to install. They fail now and then, and the queue
is down for a moment after one second. At the end, the example checks that every event is stored, rejected, or still in the
queue. The [PostgreSQL example](../postgres/README.md) uses a real database, also for the queue.

```shell
go run . -addr localhost:8080
```

Open http://localhost:8080/pipeline/ to watch it, or read the metrics:

```shell
curl localhost:8080/metrics
```

![](shapes/network.svg)

```shell
go run . -draw bin/network.gv
dot -Tsvg -o shapes/network.svg bin/network.gv
```
