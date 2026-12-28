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

#### What you see on the dashboard

The example makes up its own traffic: about 500 events per second, for 20 accounts. Things go wrong on purpose:

| What goes wrong                                   | How often             | What happens                                                                 |
|---------------------------------------------------|-----------------------|------------------------------------------------------------------------------|
| A message is cut off                              | 1% of the messages    | `decode` fails, and the message is stored as rejected.                       |
| The account is closed                             | 1% of the events      | `price` fails, and the event is stored as rejected. A retry wouldn't help.   |
| The account API is busy                           | 5% of the calls       | `price` tries again.                                                         |
| The database is busy, or the connection gets lost | 10% of the calls      | `store` tries again. If the events were stored already, they are skipped.    |
| The queue is busy when a message is done          | 5% of the calls       | It counts as a failed ack. The message is delivered again, and skipped.      |
| The queue is down                                 | Once, after a second  | The pipeline fails, and is started again.                                    |

So it is normal that **Failed**, the retries and the failed acks keep growing. These are the steps:

| Step          | What it does                                                                                        |
|---------------|-----------------------------------------------------------------------------------------------------|
| `receive`     | Takes messages from the queue, and acknowledges them when they are done.                            |
| `limit`       | Sets aside messages that were delivered more than 20 times, as they may crash the service.          |
| `decode`      | Turns a message into an event.                                                                      |
| `price`       | Asks the account API for the price, with 8 calls at a time.                                         |
| `batch`       | Groups the events of each account.                                                                  |
| `store`       | Stores a batch in the database.                                                                     |
| `price-later` | Lets only events pass that got no price because the API kept failing.                               |
| `unpriced`    | Gives these events back to the queue, to try again later.                                           |
| `unstored`    | Does the same with batches that could not be stored.                                                |
| `no-account`  | Lets only events of closed accounts pass.                                                           |
| `exhausted`, `malformed`, `closed` | Add the reason to messages and events that can never be processed.             |
| `rejected`    | Merges them.                                                                                        |
| `reject`      | Stores them in the database, with the reason.                                                       |

`unpriced`, `unstored` and `exhausted` usually show 0, because nearly every call works after a few retries.

**To see a slow step**, change `pipe.Replicas(8)` of the step `price` in [main.go](main.go) to `pipe.Replicas(2)`, and run the example
again. Two calls at a time are not enough for 500 events per second. `price` is busy nearly all the time and is named as the slowest
step, the steps before it are blocked, and the ones after it have less to do. The events that it can't keep up with wait in the queue.

![](shapes/network.svg)

```shell
go run . -draw bin/network.gv
dot -Tsvg -o shapes/network.svg bin/network.gv
```
