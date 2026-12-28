# Acknowledgements

Most queues deliver a message again unless they are told that it is done. With `Consume`, Glow tells them only after
everything made from the message is done. No message is lost when the process crashes, and your steps don't have to carry a
receipt.

```go
messages := pipe.Consume(p, queue, pipe.MaxInFlight(500)) // instead of Read
events, malformed := pipe.TryMap(messages, decode)
unstored := pipe.TryCapture(pipe.Batch(events, 100, time.Second), insertAll)

malformed.Capture(storeRejected)                               // done, never delivered again
unstored.Redeliver(pipe.Exponential(time.Second, time.Minute)) // not done, deliver again later
```

**An item can be processed more than once.** If the process crashes after `insertAll` and before the acknowledgement, the
message comes again. Make functions safe to repeat, for example by using the ID of the event as the key of the insert.

## When is an item done?

| What happens to it                                          | What the source is told                        |
|-------------------------------------------------------------|------------------------------------------------|
| All steps have finished their work for it                   | `Ack`                                          |
| `Filter` drops it, or `Map` emits nothing                   | `Ack`. Dropping is a result too.               |
| It gets to `Redeliver`, or something made from it does      | `Release`                                      |
| Only a `Take` that has enough was left to receive it        | `Release`, uncounted                           |
| The run ends first                                          | `Release`, uncounted unless it ended the run   |
| The process crashes                                         | Nothing. The source finds out on its own.      |

"Uncounted" means that the item is not to blame, so the source should not count the attempt if it can avoid that.

`Redeliver` returns the whole item. Branches that were done with it process it again, and a failed batch returns all of its
items.

`Collect` and `Count` acknowledge an item when they receive it, and their results are lost in a crash. Don't use them where no
item may be lost.

## Write a source

A source has one method:

```go
func (q *Queue) Receive(ctx context.Context, emit func(pipe.Delivery[Message]) bool) error {
	for ctx.Err() == nil {
		m, err := q.next(ctx)
		if err != nil {
			return err
		}
		if !emit(pipe.Delivery[Message]{
			Item:    m,
			ID:      m.ID,
			Attempt: m.Attempt,
			Ack:     func(ctx context.Context) error { return q.delete(ctx, m) },
			Release: func(ctx context.Context, r pipe.Redelivery) error { return q.release(ctx, m, r.After) },
		}) {
			return nil // not accepted, the message still belongs to the queue
		}
	}
	return nil
}
```

- **An accepted item is in progress until `Ack` or `Release` is called.** That can be after `Receive` has returned, so keep the
  connection open. If the queue has a timeout for messages, extend it until then.
- **Exactly one of the two is called**, once, before `Run` returns. Calls are concurrent, so a source can group them.
- **Calls have 5 seconds after everything else has ended.** Then their context is done, and they must return.
- **If a call fails, the run goes on.** `AckFailed` in `Stats` counts these calls. The source should deliver the item again.

## Rules for steps

- **A `Batch` needs a time limit.** Otherwise it could wait for items that can't arrive, because too many are in progress.
  `Run` returns `ErrBadBatch`.
- **Wait for the goroutines you start.** If a function emits after it has returned without an error, the item is lost, so the
  run ends with `ErrLateEmit`.
- **Don't return `glow.ErrNodeGoingAway`.** The items sent to the step would be lost, so the run ends with an error.
- **Don't hold back items in your own code** for longer than needed. If `MaxInFlight` items are waiting there, no more arrive.

`MaxInFlight(n)` limits how many items are in progress, 1000 by default. Set it lower if items are large, or if the queue
allows fewer.

## Design notes

- **`Consume` is a step of its own, not an option of `Read`**, because its function needs a way to be told. The name also shows
  which pipelines are safe in a crash.
- **We don't promise that an item is processed exactly once.** No library can do that for calls to other systems.
- **It costs about 0.7 µs per item** in a pipeline of five steps, measured on an Apple M1 Max. Pipelines that use `Read` don't
  count anything.
