# Metrics

`Pipeline.Stats` answers three questions about a running pipeline: is it working, what fails, and which step is slow.

```go
for _, s := range p.Stats() {
	fmt.Println(s.Step, s.In, s.Out, s.Retries, s.Failed, s.Busy)
}
```

Call it at any time. Metrics are always on, so there is nothing to set up.

## What is measured

| Field           | Meaning                                                               |
|-----------------|-----------------------------------------------------------------------|
| `Step`          | Key of the step. Set it with `pipe.Key`.                              |
| `Replicas`      | Number of replicas. The values below are totals for all of them.      |
| `In`            | Items received.                                                       |
| `Out`           | Items emitted.                                                        |
| `Retries`       | Calls repeated after an error.                                        |
| `Failed`        | Items that still failed after all the retries.                        |
| `AckFailed`     | Calls of `Ack` or `Release` that failed, only for `Consume`.          |
| `Lost`          | Items that the source took back before they were done, only for `Consume`. |
| `LimiterFailed` | Errors of the limiter, only for `RateLimiter`.                        |
| `Late`          | Items dropped because they were emitted after your function returned. |
| `Busy`          | Time spent in your function.                                          |
| `Waiting`       | Time spent waiting for a retry delay or a rate limit.                 |
| `Blocked`       | Time spent waiting for the next step to take an item.                 |
| `Idle`          | Time spent waiting for input, or for the run to end.                  |
| `InFlight`      | Items not acknowledged or released yet, only for `Consume`.           |
| `Oldest`        | How long the oldest of them has been in progress.                     |

A replica is always doing exactly one of `Busy`, `Waiting`, `Blocked` and `Idle`, so they add up to the length of the run times the number of
replicas. Calls in progress are included: a call that hangs shows up as a step that stays busy.

`Late` should be zero. If it isn't, a function has started a goroutine and returned without waiting for it, and data is lost.
The exception is a call that failed: what it emits is not used anyway. Data dropped because the run is ending doesn't count.

Items waiting in a `Buffer` count as `Out` of the previous step, but not yet as `In` of the next one.

## Find the slow step

| Mostly    | What it means                                         | What to do                                           |
|-----------|-------------------------------------------------------|------------------------------------------------------|
| `Busy`    | This is the slow step.                                | Add replicas, or make the function faster.           |
| `Waiting` | The rate limit or the retries hold it back.           | Raise the limit, or find out why calls fail.         |
| `Blocked` | A later step is slow.                                 | Look further down. `Buffer` helps with short delays. |
| `Idle`    | An earlier step is slow, or there isn't enough input. | Look further up.                                     |

`Read` is the exception. Its function also waits for the input, such as a queue, and that time counts as `Busy`.

To see all of this on a web page while the pipeline runs, use the [dashboard](dashboard.md).

## Export the values

Values never go down, and carry over from run to run, so they map directly to counters in Prometheus and similar systems.
`InFlight` and `Oldest` are the exception. They tell how it is now, so they are gauges. For
a start, the standard library is enough:

```go
expvar.Publish("orders", expvar.Func(func() any { return p.Stats() }))
```

The [ingest example](../examples/ingest/README.md) serves them in the Prometheus format.

## Measure something else

`Stats` has no distribution of call times, such as the 99th percentile. Measure it in your function, or use
`glow.Middleware`, which wraps the function of every node and also suits tracing.

Keep in mind that middleware works on nodes, not steps. Each replica is a node, `TryMap` adds two more, and the time it
measures includes retries, delays and waiting for the next step.

## Design notes

- **Metrics are always on** because you need them most when something is already wrong. They cost about 0.1 µs per item
  and step, measured on an Apple M1 Max.
- **You read the values; Glow doesn't push them.** That way there is no interface to implement, and no dependency on a metrics
  library.
- **Values are per step, not per replica.** Replicas do the same work, so the difference between them is mostly noise.
