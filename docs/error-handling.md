# Error handling

By default, an error returned by a step ends the run, and `Run` returns it with the key of the step. This guide shows how to
retry, how to set failed items aside, and when to do which.

| What goes wrong                              | What to use                              |
|----------------------------------------------|------------------------------------------|
| An item is malformed                         | `TryMap`                                 |
| An API is overloaded, or the network is down | `Retry`                                  |
| An API keeps failing                         | `Retry` with `TryMap`                    |
| An API doesn't know the item                 | `Permanent` with `TryMap`                |
| The output can't be written                  | Nothing, let the error end the run       |
| The process is told to exit                  | `glow.StopOnDone` and `glow.StopGracetime` |

The [enrich example](../examples/enrich/README.md) covers all of these.

## Retry a call

```go
orders.Map(enrich, pipe.Retry(5, pipe.Exponential(100*time.Millisecond, 10*time.Second)))
```

`Retry(n, delay)` retries a failed call up to `n` times. It works with `Map`, `TryMap`, `Capture`, `TryCapture` and
`Through`, where it repeats a failed call of the queue. Using it with any other step makes `Run` return `ErrBadOption`.

- `delay` is any `func(retry int) time.Duration`. `Exponential(first, most)` doubles the delay each time, up to `most`, and
  randomizes it so that replicas don't retry all at once.
- Wrap an error with `pipe.Permanent` when retrying can't help, for example after a 404 response. The item counts as failed right
  away. A [queue](queues.md) or a [limiter](rate-limiting.md#share-a-limit-between-processes) of your own can return it too.
- What a failed attempt has emitted is dropped. Items are sent only after the function succeeds, so the next step never sees
  them twice.
- A replica stays with its item until the item is done. This slows down the steps before it, which is what an overloaded API
  needs.

To limit the time of a single attempt, use `context.WithTimeout` in the function.

## Set failed items aside

`TryMap` returns two streams: the results, and the items that failed after all the retries.

```go
orders, badLines := pipe.TryMap(lines, parse)
enriched, badOrders := pipe.TryMap(orders, enrich, pipe.Replicas(8), pipe.Retry(5, backoff))

enriched.Capture(write)
badLines.Capture(rejectLine)
badOrders.Capture(rejectOrder)
```

A `Failed[T]` has the item, the last error and the number of attempts. It is a regular stream: count it, store it, or send it
to a queue. `TryCapture` returns only the failed items, as there are no results.

You can't forget about failed items by accident. The compiler complains about an unused variable, and `Run` returns
`ErrUnusedStream` for a stream that goes nowhere.

When the run ends early, items that were still in progress are in neither stream. After a stop with a grace period, `Run`
returns `glow.ErrGraceExceeded` if there were any.

## Count failures

`Pipeline.Stats` reports the retries and failed items of each step. See the [metrics guide](metrics.md).

## What Glow doesn't do

- **Save data.** Items in progress are lost if the process is killed. Read from a source that delivers them again, and make
  the last step safe to repeat. The [ingest example](../examples/ingest/README.md) shows how.
- **Recover from panics.** A panic is a bug, and still crashes the process.

## Design notes

- **Failing is the default** because dropping bad data silently is worse than stopping.
- **We chose two streams over an error callback.** A callback loses the type of the item, and needs its own way to stop, wait
  and report errors.
- **We chose two streams over a stream of results** that hold either a value or an error, because every later step would have
  to check for errors.
- **`TryMap` is a function, not a method,** because Go doesn't allow a method of `Stream[T]` to return `Stream[Failed[T]]`.
