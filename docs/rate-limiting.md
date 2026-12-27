# Rate limiting in pipelines

Status: implemented in package `pipe`.

## Problem

Most APIs limit the number of requests, for example 50 per second. `Replicas` limits how many requests are made at the same
time, but not how many are made in a second: 8 replicas make 80 requests per second if each takes 100ms, and 800 if each
takes 10ms. `Retry` makes it worse, as rejected requests are sent again.

## Usage

```go
Map(enrich, pipe.Replicas(8), pipe.Rate(50, time.Second))
```

`Rate(n, per)` calls the function of the step at most `n` times in any period of `per`. It works for the same steps as
`Retry`: `Map`, `TryMap`, `Capture` and `TryCapture`.

## Behavior

- **Replicas share the limit.** It is a limit of the step, no matter how many replicas it has.
- **Retries count.** Every call of the function counts, as every one is a request for the API. The delay of a retry comes
  first, and then the retry waits for its turn like any other call.
- **Any period.** There are never more than `n` calls in a period, wherever it starts. Limits that are reset every second
  allow twice as many around the reset.
- **Bursts.** The first `n` calls are made right away. To spread the calls evenly, use a shorter period:
  `Rate(1, 20*time.Millisecond)` instead of `Rate(50, time.Second)`.
- **Waiting** slows down the steps before it, no data is dropped. It is cut short when the run ends.
- **Runs.** The limit is kept between the runs of a Pipeline, as the API doesn't know about them.

The time of a call is measured when it starts. An API sees requests a bit later, and not always after the same delay, so
leave a small margin when its limit is strict.

## Sharing a limit

An option can be used for more than one step, also in different pipelines. All of them share the limit:

```go
limit := pipe.Rate(50, time.Second)

customers := ids.Map(getCustomer, limit)
orders := ids.Map(getOrders, limit)
```

A step can have more than one limit, for example per second and per minute.

## With batches

The limit is for calls, not for data points. Together with `Batch`, 50 calls per second with 100 items each make 5000 items
per second:

```go
pipe.Batch(rows, 100, time.Second).Capture(insertAll, pipe.Rate(50, time.Second))
```

## Decisions

1. **Times of the last `n` calls are kept**, instead of the more common token bucket. A bucket of 50 tokens allows close to
   100 calls in the first second: 50 at once, and 50 more as it is refilled.
2. **An option of a step**, not a step on its own. A separate step would limit data points instead of calls, and would not
   know about retries.
3. **Not for `Read`.** Its function is called only once. A limit on the next step slows it down too.

## Left out

- **Limits from the response**, such as the `Retry-After` header. The function can wait on its own before it returns an error.
- **Limits shared between processes.** They need a shared storage.
