# Error handling in pipelines

Status: implemented in package `pipe`.

## What it must cover

A pipeline that is common in real services, see [the example](../examples/enrich):

```
orders.csv -> parse -> enrich (HTTP API) -> write
                |           |
                +-----------+--> rejected orders
```

| What goes wrong                           | What should happen                                      |
|-------------------------------------------|---------------------------------------------------------|
| A line can't be parsed                    | Reject the line, don't try again, go on with the others |
| API is overloaded, or the network is down | Try again, waiting longer each time                     |
| API still fails after a few attempts      | Reject the order with the reason, go on                 |
| API doesn't know the customer             | Reject the order, don't try again                       |
| Output file can't be written              | Stop, nothing useful can be done                        |
| Service is shutting down                  | Finish the orders in progress, don't reject them        |

Without error handling, every error stops the whole run. That is right only for the output file, so it remains the
default, and the rest is added where it is needed.

## Retries

```go
Map(enrich, pipe.Retry(5, pipe.Exponential(100*time.Millisecond, 10*time.Second)))
```

- `Retry(n, delay)` calls the function up to `n` more times for the same data point. It works for `Map`, `TryMap`,
  `Capture` and `TryCapture`. For other steps it is an error returned from `Run`: `Read` would produce the same data
  again, and the rest can't fail.
- `delay` is any `func(retry int) time.Duration`. `Exponential(first, most)` doubles the delay every time, and waits for a
  random part of it, at least a half, so that replicas don't try again all at once.
- `pipe.Permanent(err)` marks an error that is not worth another attempt.
- Data emitted by a failed attempt is dropped. It is held back until the function returns, otherwise the next steps would
  receive it twice.
- A replica waits for its data point and doesn't take another one meanwhile. This keeps the order, and slows down the
  steps before it when the API is overloaded.

## Failed data

```go
orders, badLines := pipe.TryMap(lines, parse)
enriched, unknown := pipe.TryMap(orders, enrich, pipe.Replicas(8), pipe.Retry(5, backoff))
enriched.Capture(write)

badLines.Capture(rejectLine)
unknown.Capture(rejectOrder)
```

- `TryMap` returns two streams: the results, and `Failed[T]` with the data point, the error and the number of attempts.
  `TryCapture` returns only the failed ones.
- They are functions, not methods: Go doesn't allow a method of `Stream[T]` to return `Stream[Failed[T]]`.
- Failed data is a regular Stream. It can be counted, stored, or processed in another way.
- It can't be forgotten. The compiler wants both values to be used, and a Stream that goes nowhere is an error.
- Data points that didn't finish because the run is ending are not failed. They are not in either stream.

## Metrics

A `glow.Middleware` sees one call for each data point, with all of its retries. It doesn't see an error handled by `TryMap`
or `TryCapture`, as it is data by then. Count the failed Stream instead, `Failed.Attempts` has the number of attempts.

## Decisions

1. **Two streams instead of a callback.** `OnError(func(item any, err error))` is shorter, but loses the type of the item, and
   needs its own way to stop, wait and report errors.
2. **Two streams instead of `Stream[Result[T]]`.** One Stream with either a value or an error makes every next step check
   for errors.
3. **Failing is the default.** Dropping bad data silently is worse than stopping.

## Left out

- **Timeout for an attempt:** `context.WithTimeout` in the function does it.
- **Saving failed data between runs:** a `Capture` can write it to a file or a queue, and a `Read` can read it back.
- **Exactly-once delivery:** nothing is saved, so data in progress is lost if the process is killed.
- **Panics:** they are bugs, and still crash the process.
