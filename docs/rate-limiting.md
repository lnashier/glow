# Rate limiting

Most APIs limit the number of requests, for example to 50 per second. `Replicas` limits how many calls run at the same time,
but not how many start in a second: 8 replicas make 80 calls per second if each takes 100ms, and 800 if each takes 10ms.

## Limit a step

```go
ids.Map(getCustomer, pipe.Replicas(8), pipe.Rate(50, time.Second))
```

`Rate(n, per)` starts at most `n` calls in any period of `per`. It works with `Map`, `TryMap`, `Capture`, `TryCapture` and
`Through`, where it limits the calls of the queue. Using it with any other step makes `Run` return `ErrBadOption`.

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

## Share a limit between processes

`Rate` counts the calls of one process. When several machines call the same API, bring a limiter that all of them ask:

```go
ids.Map(getCustomer, pipe.Replicas(8), pipe.RateLimiter(limiter))
```

A limiter has one method. This interface is new in v0.5.0, and may still change before v1.0:

```go
type Limiter interface {
	// Wait returns nil when the call may start, and counts it. It returns an error if ctx is done first, or if it can't find out.
	Wait(ctx context.Context) error
}
```

Glow has no limiter for a particular server, for the same reasons as for [queues](queues.md#design-notes). Most client libraries
of key-value stores have one already, and then `Wait` is a few lines:

```go
func (l *Limiter) Wait(ctx context.Context) error {
	for {
		after, err := l.store.Take(ctx, "orders-api") // zero if the call may start now
		if err != nil || after == 0 {
			return err
		}
		select {
		case <-time.After(after):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
```

- **If the limiter can't be reached, the step waits** and asks again, with a growing delay up to 5 seconds. This doesn't use up
  retries, and no item fails. Going on without a limit could get you blocked by the API. `LimiterFailed` in `Stats` counts these
  errors. When you stop the pipeline meanwhile, items that come from `Consume` go back to their source.
- **To give up, return `pipe.Permanent(err)`**, for example after a wrong password. The run ends then.
- **Each call asks once**, retries too. So a call takes longer by the time of one request to the limiter.
- With `Rate` at the same step, a call waits for the limiter first, then for `Rate`.

Package `limitertest` checks your limiter. It simulates several processes that call as fast as they can:

```go
func TestLimiter(t *testing.T) {
	const n, per = 20, 200 * time.Millisecond
	limitertest.Run(t, n, per, func(t *testing.T) func() pipe.Limiter {
		name := t.Name() // each test needs a new limit
		return func() pipe.Limiter { return newLimiter(name, n, per) }
	})
}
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

## Design notes

- **We keep the times of the last `n` calls** instead of using the more common token bucket. A bucket of 50 tokens allows close
  to 100 calls in the first second: 50 at once, and 50 more while it refills.
- **`Rate` is an option, not a step.** A separate step would limit items instead of calls, and wouldn't know about retries.
- **`Read` has no limit** because its function is called only once. A limit on the next step slows it down too.
