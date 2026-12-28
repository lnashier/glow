# Batching

Most databases, queues and APIs accept many items in one call. Batching turns 100 round trips into one.

## Batch items

```go
batches := pipe.Batch(orders, 100, time.Second) // Stream[[]Order]
batches.Capture(insertAll, pipe.Retry(5, backoff))
```

`Batch(stream, size, wait)` sends a batch as soon as one of these happens:

- It has `size` items.
- `wait` has passed since its first item arrived.
- The input has ended.

A batch is never empty. With a `wait` of zero there is no time limit, so only the last batch can be smaller than `size`.
After `Consume`, a time limit is needed, see [acknowledgements](acknowledgements.md).

## Batch by key

Use `BatchBy` when only items that belong together can be stored together, such as the rows of one table:

```go
batches := pipe.BatchBy(orders, func(o Order) string { return o.Customer }, 100, time.Second)
batches.Capture(func(ctx context.Context, b pipe.KeyBatch[string, Order]) error {
	return store(ctx, b.Key, b.Items)
})
```

Each key gets its own batch, with its own `size` and `wait`.

To limit memory, a step keeps at most 1000 batches open. When it needs one more, it sends the oldest one early. If you have
many more keys than that, most batches will be small: raise the limit with `pipe.MaxOpen(n)`, or sort the input by key. The
step holds up to `MaxOpen` × `size` items.

## What to expect

- **Order.** Items stay in order within a batch. Batches made by `Batch` stay in order too; with `BatchBy`, only those of the
  same key do.
- **Memory.** `Batch` holds one batch at a time. While the next step is busy, it stops reading.
- **Stopping.** With a grace period, unfinished batches are sent. Without one, they are dropped with everything else in
  progress.
- **Replicas.** Each replica fills its own batches, which is rarely what you want. Add replicas to the step that processes the
  batches instead.
- **Errors.** The next step retries a batch as a whole, and `TryCapture` returns a `Failed[[]Order]`. When only some items of
  a batch can fail, emit them from the function:

  ```go
  rejected := batches.Map(insertAll) // emits the rows that the database refused
  ```

## Write your own grouping

`Batch` is built on `glow.StreamFunc`, a node function that is called once and reads the data itself. Use it for anything that
depends on several items or on time, such as windows or removing duplicates:

```go
glow.StreamFunc(func(ctx context.Context, in <-chan any, emit func(any)) error {
	for data := range in {
		// ...
	}
	if ctx.Err() == nil {
		// The input has ended. Emit what is left.
	}
	return nil
})
```

Check the context after the loop. The channel is also closed when the run is cut short, and then the data is incomplete.

## Design notes

- **`size` is required** because a batch limited only by time could use up the memory.
- **`wait` starts with the first item of a batch**, not on a fixed schedule, so it is the longest delay that batching adds
  while the next step keeps up.
- **`StreamFunc` replaces a hook for the end of the input.** The hook would be smaller, but wouldn't cover the time limit.
- **`Batch` is a function, not a method,** because Go doesn't allow a method of `Stream[T]` to return `Stream[[]T]`.
- **There is no limit by size in bytes.** We can add one as an option when somebody needs it.
