# Batching in pipelines

Status: implemented in package `pipe`.

## Problem

Writing 100 rows to a database one at a time takes 100 round trips. Most databases, queues and APIs accept many items in
one call, so a pipeline needs a way to group data before such a step.

## Usage

```go
rows := pipe.Batch(orders, 100, time.Second) // Stream[[]Order]
rows.Capture(insertAll, pipe.Retry(5, backoff))
```

`Batch(stream, size, wait)` sends a batch as soon as one of these happens:

- it has `size` data points
- `wait` has passed since the first data point of the batch arrived, so data doesn't get stuck when it arrives slowly
- there is no more input

There are never empty batches. With `wait` of zero there is no time limit, and only the last batch can be smaller.

## Behavior

- **Order:** data points stay in order, within a batch and between batches.
- **Memory:** a step holds at most one batch. While the next step is busy it doesn't read more data, so batches don't grow
  over `size`.
- **Stopping:** with a grace period, the last batch is sent like any other data. Without it, or when the context is done, it
  is dropped with the rest of the data in progress.
- **Replicas:** each replica makes its own batches. It is rarely useful, use replicas for the step that processes them.
- **Failures:** a batch is one data point for the next step. It is retried as a whole, and `TryCapture` returns
  `Failed[[]Order]`. When only some of the items can fail, let the function emit them:

  ```go
  rejected := rows.Map(insertAll) // emits the rows refused by the database
  ```

## Batches by key

Some data can only be stored together when it belongs together: rows of one table, or orders of one customer.

```go
batches := pipe.BatchBy(orders, func(o Order) string { return o.Customer }, 100, time.Second)
batches.Capture(func(ctx context.Context, b pipe.KeyBatch[string, Order]) error {
	return store(ctx, b.Key, b.Items)
})
```

- Each key has its own batch, with its own `size` and `wait`.
- At most 1000 batches are filled at the same time. When one more is needed, the oldest one is sent before it is full.
  `pipe.MaxOpen(n)` changes the limit. The step holds up to `MaxOpen` times `size` data points.
- With many more keys than `MaxOpen`, most of the batches are small. Increase the limit, or sort the data by key first.
- Data with the same key stays in order. With replicas of the `BatchBy` step it doesn't, as each replica makes its own
  batches. Use replicas for the next step instead, if the order of batches doesn't matter.

## What the core needed

A Node Function is called for each data point, so it can't know that there is no more input, or do anything while no data
arrives. Batching needs both.

`glow.StreamFunc` is a new kind of Node Function that is called once, and reads data on its own:

```go
glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
	for data := range in {
		...
	}
	if ctx.Err() == nil {
		... // no more input, emit what is left
	}
	return nil
})
```

It can be used for anything that depends on more than one data point: windows, removing duplicates, limiting the rate,
or totals emitted at the end.

## Decisions

1. **A function, not a method.** Go doesn't allow a method of `Stream[T]` to return `Stream[[]T]`, same as with `TryMap`.
2. **`size` is required.** A batch limited only by time could use all the memory.
3. **`wait` counts from the first data point of a batch**, not on a fixed schedule. It is a promise about the longest delay
   added by batching.
4. **`StreamFunc` instead of a hook for the end of input.** The hook would be smaller, but would not cover the time limit.

## Left out

- **Limit by size in bytes:** can be added as an option when it is needed.
