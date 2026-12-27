# Metrics of pipelines

Status: implemented in package `pipe`.

## Problem

People running a pipeline in production ask three questions:

1. Is it working, and how much?
2. What fails, and how often?
3. It is too slow, which step should be changed?

`glow.Middleware` answers only a part of that, as it sees calls of the nodes. It doesn't know about retries and failed data
points, reports each replica separately, and counts waiting for the next step as time spent in this one. So every step
before a slow one looks slow too.

## Usage

```go
for _, s := range p.Stats() {
	fmt.Println(s.Step, s.In, s.Out, s.Retries, s.Failed, s.Busy)
}
```

`Stats` can be called at any time, also while the pipeline is running. There is nothing to turn on.

## What is measured

| Field      | Meaning                                                                    |
|------------|----------------------------------------------------------------------------|
| `Step`     | key of the step, see `pipe.Key`                                            |
| `Replicas` | number of replicas, all the values below are for all of them together      |
| `In`       | data points received                                                       |
| `Out`      | data points emitted                                                        |
| `Retries`  | calls made again after an error                                            |
| `Failed`   | data points given up on, after all the retries                             |
| `Busy`     | time in the function of the step                                           |
| `Waiting`  | time waiting for the delay of a retry, or for the rate limit               |
| `Blocked`  | time waiting for the next step to take the data                            |
| `Idle`     | time waiting for data, or for the rest of the pipeline after it was done   |

At any moment of a run, a replica is doing exactly one of the four things that are timed. They always add up to the time of
the run multiplied by the number of replicas, and time of a call that is still in progress is included. A call that hangs is
visible as a step that is only busy.

## Finding the slow step

Look at where the time goes:

| Mostly    | Meaning                                                       | What to do                                  |
|-----------|---------------------------------------------------------------|---------------------------------------------|
| `Busy`    | this is the slow step                                         | add replicas, or make the function faster   |
| `Waiting` | held back by the rate limit, or by retries if there are many  | raise the limit, or find out why calls fail |
| `Blocked` | a step after this one is slow                                 | look further down                           |
| `Idle`    | a step before this one is slow, or there is not enough input  | look further up, or do nothing              |

`Read` is different. Its function is also the one waiting for input, such as a queue, so that time is `Busy`.

## Sending to a metrics system

Values only grow, also over more than one run of the same pipeline. So they fit counters of Prometheus and similar systems,
which calculate rates on their own. The standard library is enough for a start:

```go
expvar.Publish("orders", expvar.Func(func() any { return p.Stats() }))
```

[The ingest example](../examples/ingest) serves them in the format of Prometheus.

## Decisions

1. **Always on.** Metrics are needed most when something is already wrong, and that is too late to turn them on. The cost is
   small next to passing data between steps.
2. **Values are read, not pushed.** There is no interface to implement, and no dependency on a metrics library.
3. **Per step, not per replica.** Replicas do the same work, so the difference between them is mostly noise.
4. **Internal nodes are left out.** For example `TryMap` is made of three nodes, but it is one step.

## Left out

- **Distribution of call times**, such as the 99th percentile. Buckets depend on the service, so measure it in the function of
  the step, or with `glow.Middleware`.
- **Tracing.** Use `glow.Middleware`.
