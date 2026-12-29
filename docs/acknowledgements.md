# Acknowledgements

Most queues deliver a message again unless they are told that it is done. With `Consume`, Glow tells them only after
everything made from the message is done. No message is lost when the process crashes, and your steps don't have to carry a
receipt.

```go
messages := pipe.Consume(p, queue, pipe.MaxInFlight(500)) // instead of Read
events, malformed := pipe.TryMap(messages, decode)
unstored := pipe.TryCapture(pipe.Batch(events, 100, time.Second), insertAll)

malformed.Capture(storeRejected) // done, never delivered again
unstored.Redeliver(pipe.Exponential(time.Second, time.Minute), pipe.Uncounted()) // not done, deliver again later
```

**An item can be processed more than once.** If the process crashes after `insertAll` and before the acknowledgement, the
message comes again. Make functions safe to repeat, see [below](#handle-repeated-items).

## When is an item done?

| What happens to it                                          | What the source is told                        |
|-------------------------------------------------------------|------------------------------------------------|
| All steps have finished their work for it                   | `Ack`                                          |
| `Filter` drops it, or `Map` emits nothing                   | `Ack`. Dropping is a result too.               |
| It gets to `Redeliver`, or something made from it does      | `Release`                                      |
| Only a `Take` that has enough was left to receive it        | `Release`, uncounted                           |
| The source takes it back, see [below](#write-a-source)      | `Release`, uncounted. It may fail.             |
| The run ends first                                          | `Release`, uncounted unless it ended the run   |
| The process crashes                                         | Nothing. The source finds out on its own.      |

"Uncounted" means that the item is not to blame, so the source should not count the attempt if it can avoid that.

`Redeliver` returns the whole item. Branches that were done with it process it again, and a failed batch returns all of its
items.

`Collect` and `Count` acknowledge an item when they receive it, and their results are lost in a crash. Don't use them where no
item may be lost.

## Handle repeated items

Use an ID as the key of an insert, so that repeating it has no effect. If the data has no ID, take the one of the delivery:

```go
lines.Capture(func(ctx context.Context, l Line) error {
	id, _ := pipe.DeliveryOf(ctx) // such as order-17/split.0
	return db.InsertOnce(ctx, id, l)
})
```

One message can become several items, so each item made by `Map` or `TryMap` gets an ID of its own: the ID of its input, the key
of the step, and its position. Other steps pass items on with the ID they have, and so do the streams of failed items.

- **Emit the same items in the same order each time.** If a function can't do that, use an ID from the data.
- **Set `Key` on the steps that make items.** Default keys change when steps are added, and the IDs with them.
- **A batch has no ID**, and neither has anything made from it. Put the ID into the items with a `Map` before the batch.

## Set aside items that crash the process

An error can be handled, but an item that crashes the process would be delivered again and crash it again, forever.
`MaxDeliveries` stops that:

```go
messages := pipe.Consume(p, queue)
fresh, exhausted := pipe.MaxDeliveries(messages, 10) // before any step that could crash
exhausted.Capture(storeRejected)
```

A message that was delivered more than 10 times goes to the second stream.

- **The source has to count**, by setting `Attempt`. The run ends with `ErrBadOption` otherwise.
- **A crash counts for every item in progress**, and for one more that was waiting to be accepted, as nobody can know which one
  has caused it. Don't set the number too low, and store the items that were set aside, so that you can publish the healthy
  ones again.
- **`Redeliver` counts too, unless you add `Uncounted`.** Choose by what is to blame:

| Why the item goes back                            | What to use                                                          |
|---------------------------------------------------|----------------------------------------------------------------------|
| A service is down                                 | `Redeliver(delay, pipe.Uncounted())`. A long outage would set healthy items aside otherwise. |
| The item itself may be wrong, or nobody can say   | `Redeliver(delay)`. The item is set aside sooner or later.           |

Some queues count every delivery, whatever they are told. Use a larger number then: with a delay that grows to a minute, ten
deliveries take about four minutes, and a hundred more than an hour. A run that ends with an error also counts for everything in progress, so
don't let an outage end it: use `TryCapture` with `Redeliver` instead of `Capture`.

## Store items in a queue

Some sources can't deliver an item again, such as an HTTP request. Publish the item to a queue first, answer the caller, and read
it from the queue:

```go
// In the HTTP handler. The item is safe when Publish returns nil.
err := queue.Publish(ctx, pipe.Message{ID: order.ID, Body: body})

// In the pipeline
fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, queue), 10)
orders, unreadable := pipe.Decode(fresh, pipe.JSON[Order]())
```

A `Queue` is a `Source` of messages that also has `Publish`. `Decode` turns messages back into items, and returns those that it
can't decode as a stream. `JSON` is the only codec included. To use another format, implement `Codec`, which has two methods.

Glow has a queue on the local disk, `diskqueue`, and one in memory for tests, `memqueue`. For any other queue, see how to
[bring your own](queues.md#bring-your-own-queue).

### In the middle of a pipeline

`Through` saves the result of an expensive step, so that a crash doesn't repeat that step:

```go
transcripts, unreadable := pipe.Through(audio.Map(transcribe), queue, pipe.JSON[Transcript]())
```

Once an item is in the queue, it is acknowledged to its source. The next steps get it from the queue.

- **The run doesn't end by itself**, as more messages could come. Stop it. Messages left in the queue are processed in the next
  run.
- **Copies are possible**, when the process crashes after publishing and before the acknowledgement. They have the same ID, except items
  made from a `Batch`. These have none, so each copy gets a random one. Recognize them by their data.
- **`Replicas(n)` publishes and decodes up to `n` items at a time.** The order is lost then.
- **Each `Through` needs a queue of its own.** `Run` returns `ErrQueueReused` if a pipeline reads from the same one twice.
- **If the queue is full, `Through` waits.** When the run is stopped meanwhile, items that come from `Consume` go back to their
  source. Items that come from `Read` can't, and are lost if the grace period runs out. `Run` returns `ErrGraceExceeded` then.
- **Items that arrive during one call of `Publish` go into the next one together**, up to 1000. So there are few calls when they
  are slow, and nobody has to wait for a batch.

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
- **Calls have 5 seconds after everything else has ended**, or what you set with `AckTimeout`. Then their context is done, and they
  must return.
- **`Release` is needed for `Redeliver`.** The run ends with `ErrBadOption` if a source doesn't set it.
- **If a call fails, the run goes on.** `AckFailed` in `Stats` counts these calls. The source should deliver the item again.

- **If the source can take an item back**, for example because its timeout has passed and another process has the item, set `Context` of the
  delivery. When it is done, Glow stops working on the item, and then calls `Release`. See the
  [queue guide](queues.md#3-keep-messages-while-they-are-in-progress).

## Rules for steps

- **A `Batch` needs a time limit.** Otherwise it could wait for items that can't arrive, because too many are in progress.
  `Run` returns `ErrBadOption`.
- **Wait for the goroutines you start.** If a function emits after it has returned without an error, the item is lost, so the
  run ends with `ErrLateEmit`.
- **Don't return `glow.ErrNodeGoingAway`.** The items sent to the step would be lost, so the run ends with an error.
- **Look at the context in slow functions**, and pass it on to calls that take long. It is done when the run ends, or when the source has
  taken the item back. In the second case, what the function returns doesn't matter anymore, and the run goes on.
- **Don't hold back items in your own code** for longer than needed. If `MaxInFlight` items are waiting there, no more arrive.

`MaxInFlight(n)` limits how many items are in progress, 1000 by default. Set it lower if items are large, or if the queue
allows fewer.

## Watch the items in progress

`Stats` reports two more values for `Consume`: `InFlight`, the number of items that are not acknowledged or released yet, and
`Oldest`, for how long the oldest of them has been in progress. If `Oldest` keeps growing, something is stuck: a function that
never returns, or a call of `Ack`. If `InFlight` stays at `MaxInFlight`, the limit slows the pipeline down.

## Design notes

- **`Consume` is a step of its own, not an option of `Read`**, because its function needs a way to be told. The name also shows
  which pipelines are safe in a crash.
- **We don't promise that an item is processed exactly once.** No library can do that for calls to other systems.
- **It costs about 1.2 µs per item** in a pipeline of five steps, measured on an Apple M1 Max. Pipelines that use `Read` don't
  count anything.
