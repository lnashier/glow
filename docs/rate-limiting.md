# Rate limiting

Most APIs limit the number of requests, for example to 50 per second. `Replicas` limits how many calls run at the same time,
but not how many start in a second: 8 replicas make 80 calls per second if each takes 100ms, and 800 if each takes 10ms.

## Limit a step

```go
ids.Map(getCustomer, pipe.Replicas(8), pipe.Rate(50, time.Second))
```

`Rate(n, per)` starts at most `n` calls in any period of `per`. It works with `Map`, `TryMap`, `Capture` and `TryCapture`;
using it with any other step makes `Run` return `ErrBadRate`.

- **Replicas share the limit.** Adding replicas doesn't raise it.
- **Retries count.** A retry waits for its delay first, then for its turn.
- **Any period counts.** There is no reset that allows twice as many calls around it.
- **Waiting slows down the steps before it.** Nothing is dropped.
- **The limit carries over to the next run,** because the API doesn't know that a new run has started.

Leave a small margin when an API is strict. Glow measures when a call starts, and requests don't all take the same time to
arrive.

## Spread calls evenly

The first `n` calls start right away. To avoid the burst, use a shorter period:

```go
pipe.Rate(1, 20*time.Millisecond) // 50 per second, one at a time
```

## Share a limit

Pass the same option to every step that calls the same API. It also works across pipelines:

```go
limit := pipe.Rate(50, time.Second)

customers := ids.Map(getCustomer, limit)
orders := ids.Map(getOrders, limit)
```

## Combine limits

Give a step several limits when the API has several:

```go
ids.Map(getCustomer, pipe.Rate(50, time.Second), pipe.Rate(1000, time.Minute))
```

## Limit batches

`Rate` counts calls, not items. At 50 calls per second, batches of 100 send 5000 items per second:

```go
pipe.Batch(rows, 100, time.Second).Capture(insertAll, pipe.Rate(50, time.Second))
```

## What Glow doesn't do

- **Read limits from responses**, such as the `Retry-After` header. Wait in your function before returning the error.
- **Share a limit between processes.** That needs shared storage.

## Design notes

- **We keep the times of the last `n` calls** instead of using the more common token bucket. A bucket of 50 tokens allows close
  to 100 calls in the first second: 50 at once, and 50 more while it refills.
- **`Rate` is an option, not a step.** A separate step would limit items instead of calls, and wouldn't know about retries.
- **`Read` has no limit** because its function is called only once. A limit on the next step slows it down too.
