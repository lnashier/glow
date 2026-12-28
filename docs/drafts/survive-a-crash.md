# Plan: survive a crash

Status: approved on 2026-12-27, all steps are built.

## Summary

Glow can promise that **no item is lost when the process crashes**, as long as the source can deliver an item again. For
sources that can't, Glow can add a queue on the local disk. An item can be processed more than once.

Two parts, in this order:

1. **Acknowledgements.** Glow tells the source that an item is done only after everything made from it is done.
2. **A queue interface, with one implementation on disk.** It keeps items that nobody would deliver again.

Glow would not promise that a function runs exactly once. No library can do that for calls to other systems. Functions must
be safe to repeat, and Glow can help with that.

## The problem today

Items in progress exist only in memory. The [ingest example](../../examples/ingest/README.md) is crash-safe, but the developer does all the
work:

- Every type carries a `receipt` field, through every step.
- Every path has to end in `delete`: stored, malformed and rejected items. Forget one, and its messages come back forever.
- Delete too early, and a crash loses data. The compiler can't tell.

## Part 1: acknowledgements

### Usage

```go
messages := pipe.Consume(p, source, pipe.MaxInFlight(1000)) // Stream[Message], instead of Read
events, malformed := pipe.TryMap(messages, decode)
unstored := pipe.TryCapture(pipe.Batch(events, 100, time.Second), insertAll)

malformed.Capture(storeRejected)                                    // done, never delivered again
unstored.Redeliver(pipe.Exponential(time.Second, time.Minute))      // not done, deliver again later
```

There is no receipt and no delete step. Existing steps keep their signatures, and pipelines that use `Read` don't change.

```go
// Source delivers items that have to be acknowledged.
type Source[T any] interface {
	// Receive emits items until ctx is done. If emit returns false, the item was not accepted and still belongs to the source.
	Receive(ctx context.Context, emit func(Delivery[T]) bool) error
}

type Delivery[T any] struct {
	Item    T
	ID      string // the same each time the item is delivered
	Attempt int    // 1 for the first delivery, 0 if the source doesn't know

	// Glow calls one of these, once, for every item it has accepted. Calls can be concurrent, and come after Receive has
	// returned.
	Ack     func(context.Context) error             // the item is done
	Release func(context.Context, Redelivery) error // the item is not done, deliver it again
}

type Redelivery struct {
	After     time.Duration // a source that can't wait may ignore it
	Uncounted bool          // the item is not to blame, so don't count the attempt if possible
}
```

### How it works

Every item from a `Source` gets a counter of the work left. Inside the pipeline, items carry a reference to it. Middleware
and the log see only the item.

| Step                           | Effect                                                                                   |
|--------------------------------|------------------------------------------------------------------------------------------|
| A step emits an item           | Add one for each step that will receive it, before it is sent.                           |
| A step finishes an item        | Subtract one.                                                                            |
| `Filter` drops an item         | Subtract one. Dropping is a result too, and so is a `Map` that emits nothing.            |
| `Batch`, `BatchBy`             | The batch refers to all of its items, and finishes them together.                        |
| `TryMap`, `TryCapture` fail    | The failed item carries the reference on, until its stream consumes it.                  |
| `Take` drops an item           | Subtract one, and note that this part of the work was skipped.                           |
| `Redeliver` receives an item   | Subtract one, and note that the item is not done.                                        |

**A step has finished an item only if** its function returned without an error, everything it emitted was accepted, and the
run was not cut short meanwhile. Today, steps that drop an item because the run is ending also return without an error, so
the return value alone is not enough.

At zero, Glow decides once, by the first line that fits:

1. `Redeliver` has received it, or something made from it: `Release`.
2. All of the work was skipped: `Release`, uncounted. This happens to items that arrive after `Take` has enough.
3. Otherwise: `Ack`. If one branch stored the item and a `Take` in another one skipped it, the item is done. It would come
   back forever otherwise.

### Items that are not done

`Redeliver(delay)` ends a stream, like `Capture`. It is for failures that may pass, such as a database that is down. `delay` gets
the attempt, as in `Retry`, and a nil delay means at once.

- **The whole item is delivered again**, so every branch processes it again, also those that were done with it.
- **A failed batch returns all of its items.** One bad item can hold up the others, so find it in `insertAll`, or store the items
  one by one when the batch fails.
- **It counts for `MaxDeliveries`**, unless it has the option `Uncounted`. That was added after a review, because a long outage set
  healthy items aside.
- **It needs a `Source`.** `Run` returns an error if a stream with `Redeliver` can be reached from a `Read`.

### Limits on items in progress

`MaxInFlight(n)` is an option of `Consume`, 1000 by default. An item counts until its `Ack` or `Release` has returned. Without a limit, a
slow branch or acknowledgement would let more and more items pile up.

`Batch(s, 100, 0)` has no time limit, so with 50 items allowed in progress it would wait forever for the other 50. Therefore
**`Run` returns `ErrBadOption` if a `Batch` or `BatchBy` after a `Consume` has no time limit**. With one, a limit that is too low only makes
the batches smaller. Functions that hold items back on their own can still block, which Glow can't see. The guide has to say
so.

### Ending a run

| How it ends                          | Items in progress                                                                          |
|--------------------------------------|--------------------------------------------------------------------------------------------|
| Stop with a grace period             | Finished and acknowledged. What is left when it runs out is released, uncounted.           |
| Stop without a grace period          | Released, uncounted.                                                                       |
| A step fails                         | Released. Only the item that failed counts the attempt, or all items of a failed batch.    |
| The process crashes                  | Nobody can release them. The source delivers them again after its timeout, or on restart.  |

The order at the end of a run:

1. The context of `Receive` is done. The source stops taking new items, and `Receive` returns.
2. Steps finish the items in progress, within the grace period.
3. Glow releases what is left, and waits for all `Ack` and `Release` calls. They get a context of their own, which stays valid
   after the run was stopped, with a limit of 5 seconds in total.
4. `Run` returns. No call to the source is made after that.

**The source owns an item until `Ack` or `Release` is called**, not until `Receive` returns. Until then it keeps its connection open, and
extends the timeout of the item if the queue has one. As Glow always makes one of the calls, a source never extends an item
that nobody works on. If the 5 seconds are over, the context of the call is done, and the source has to give up the item.

### Other rules

- **Glow calls `Ack` outside of the steps**, so a slow source doesn't block them. A source can group calls that arrive together.
- **A failed `Ack` is not a lost item.** It is delivered again, so Glow counts the failure as `AckFailed` in `Stats` and goes on. It doesn't call
  `Release` after that.
- **Late emits**, after the function has returned, usually come from a goroutine that the function didn't wait for. Such data is
  dropped, and counted as `Late` in `Stats`. What happens depends on what the function returned:
  - **No error: the run ends** with `ErrLateEmit` and the key of the step. The item may already be acknowledged, so this can't
    be repaired, only made visible.
  - **An error: the data is dropped and counted** in `Stats`. What a failed call emits doesn't count anyway. This also covers a
    call that timed out and left a goroutine behind, and earlier attempts of a `Retry`.
  - Pipelines with `Read` go on in both cases, and count the data. Emits dropped because the run is ending are not errors.
- **A step can't leave the run** with `glow.ErrNodeGoingAway`, as items sent to it would be lost. The run ends with an error.
- **`Collect` and `Count` acknowledge an item when they receive it.** Their results are still lost in a crash, so they don't
  belong in a pipeline that has to be crash-safe. The guide has to say so.
- **Items delivered again are out of order.**

### Help with repeated items

`pipe.DeliveryOf(ctx)` returns the ID and the attempt in any function that processes a single item. Use the ID as the key of an
insert, so that repeating it has no effect.

One delivery can become several items, so they can't all have the ID of the delivery: only the first insert would have an
effect. **Each item a step emits gets its own ID**: that of its input, the key of the step, and its position, such as
`order-17/split.0` and `order-17/split.1`. It is built only when asked for. Steps that only pass items on, such as `Filter`, keep
the ID, and so do failed items. Two conditions:

- A function has to emit the same items in the same order each time. If it can't, use an ID from the data.
- Set `Key` on the steps before the insert. Default keys contain the position of the step, so they change with the pipeline.

A batch comes from many deliveries and has no ID. Put the ID into the item with a `Map` before the batch.

### Items that crash the process

```go
fresh, exhausted := pipe.MaxDeliveries(messages, 10)
```

An item that was delivered more than 10 times goes to the second stream. Without this, an item that crashes the process does
so forever. Use it right after `Consume`, before any step that could crash.

- **It needs a source that counts.** If `Attempt` is 0, the run ends with an error, as the limit would never have an effect.
- **A crash counts for every item in progress**, and for one that waits for room, as nobody can know which one caused it. Healthy items can reach the limit after
  many crashes in a row, so don't set it too low, and store the exhausted items to publish them again. Stopping or
  a failure of another item doesn't count, if the source supports `Uncounted`. Some queues always count.

### What the prototype showed

A prototype built the counters on top of the current `pipe`, outside the repository:

- **It is correct so far.** The pipeline had two branches, replicas, a batch, and items with zero to two outputs. With random
  failures, 60 inputs of 300 items took 184 runs. No item was acknowledged before all of its work was stored.
- **It looked cheap.** An item passing through three steps took about 10% longer: 2.2 µs instead of 2.0 µs, with 9 allocations
  instead of 4. Measured again with
  step 2, a pipeline of five steps takes about 35% longer: 4.5 µs instead of 3.3 µs.

It didn't cover `TryMap`, `Merge`, `Take`, `Redeliver`, IDs, ending a run, or killing the process.

## Part 2: a queue, with one on disk

Some sources can't deliver an item twice, such as an HTTP handler. Store the item first, answer the caller, then process it.

### Usage

```go
queue, err := diskqueue.Open("/var/lib/orders", diskqueue.MaxBytes(10<<30))
// handle err
defer queue.Close()

// In the HTTP handler. The item is safe when Publish returns nil.
err = queue.Publish(ctx, pipe.Message{ID: order.ID, Body: body})

// In the pipeline
fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, queue), 10)
orders, unreadable := pipe.Decode(fresh, pipe.JSON[Order]())
```

A queue is a `Source` of messages. `Decode` is a step of its own, so a message that can't be decoded goes to a stream of failed
items, and one that crashes the decoder is caught by `MaxDeliveries`.

### The interface

```go
type Queue interface {
	Publish(ctx context.Context, messages ...Message) error // returns nil when all the messages are safe
	Source[Message]
}

type Message struct {
	ID      string            // identifies the item, becomes Delivery.ID. The queue sets it if empty.
	Key     string            // groups items that belong together, optional
	Headers map[string]string // for example the version of the codec, or a trace
	Body    []byte
}
```

If `Publish` returns an error, some of the messages may be stored anyway. Publish them again with the same IDs. A queue doesn't
have to remove copies, but they have the same ID, so an insert with that ID stays safe.

This is the same interface that the [plan for several machines](several-machines.md) needs. Replacing the disk queue with a
shared one is then a change of one line.

### Saving the result of a step

A queue can also save the result of an expensive step in the middle of a pipeline, so a crash doesn't repeat that step:

```go
transcripts, unreadable := pipe.Through(audio.Map(transcribe), transcriptQueue, pipe.JSON[Transcript]())
```

`Through` publishes each item, acknowledges it upstream once `Publish` has returned, and goes on reading from the queue.

- **Each `Through` needs a queue of its own.** Sharing one would mix different types of items. `Run` returns an error if a
  pipeline uses the same queue twice.
- **It publishes in groups.** All items that arrive during one `Publish` go into the next one, without waiting for more. One at
  a time would limit the disk queue to about 200 items per second, see below.
- **Copies keep their ID.** After a crash between publishing and acknowledging, the item is published again. `Through` uses the ID of
  the item as `Message.ID`, so both copies have the same one. After a `Read` there is no ID, and the queue sets one.
- **The run doesn't end by itself**, as the queue can't know that nothing more will come. It runs until it is stopped, and `Collect`
  and `Count` then cover only this run. Published items that are not processed yet stay in the queue for the next run.
- **If the queue is full, `Through` waits** and tries again. When the run is stopped meanwhile, nothing takes messages out of the
  queue anymore, so items from `Consume` are released, uncounted, instead of using up the grace period. Other errors of
  `Publish` end the run, unless `Retry` is used.

The queue in memory is for tests. It loses its items with the process.

### The disk queue

An append-only log, split into files, using only the standard library.

**Storing**

- Each record has a checksum. `Publish` returns after the data is synced to disk, and calls that arrive together share one sync.
  A new file also needs a sync of its directory.
- Acknowledgements and attempts go to a second log. **An attempt is written before the item is delivered**, so that the count
  survives a crash. These writes are not synced: they survive a crash of the process, and after a crash of the machine an item
  is at worst delivered or counted once more or less.
- A file is deleted once everything in it is acknowledged. If only a few items are left in an old file, they are copied to the
  end of the log and synced first, so one stuck item can't fill the disk. The old state says that there is a copy, because after
  a crash both can be there.

**When something goes wrong**

| Problem                              | What the queue does                                                                              |
|--------------------------------------|--------------------------------------------------------------------------------------------------|
| `MaxBytes` is reached, or the disk is full | `Publish` returns `pipe.ErrQueueFull` at once, so an HTTP handler can answer 503. A half-written record is removed. |
| A sync fails                         | `Publish` fails, also for all calls sharing the sync, and so does everything after it until the queue is opened again. Trying the sync again is not safe, as the system may have dropped the data. |
| Bad record in the last group written | Usually it was never confirmed to the caller. `Open` drops that group from the bad record on. Damage to a confirmed group looks the same, so there it goes unnoticed. |
| Bad record before a later group      | Stored data is damaged, as a group is only written after the previous one was synced. `Open` returns `ErrDamaged` with the file and position. With the option `SkipDamaged`, it goes on after the damage and reports what was skipped. |
| Opened twice                         | `Open` returns an error. The lock on the directory ends with the process, also after a crash.    |

**Limits**

- One process at a time, on a local disk. File locks and syncs are not reliable on network drives.
- Linux, macOS and Windows. On other systems, `Open` returns an error. Windows can't sync a directory, so there the queue
  renames files with a write-through, which is weaker after a loss of power.
- It protects from a crash of the process or the machine, but not from losing the disk. Use a shared queue for that.

Sharing syncs is not optional. Measured on an Apple M1 Max with records of 1 KB:

| Records per sync | Records per second |
|------------------|--------------------|
| 1                | 194                |
| 10               | 1,814              |
| 100              | 14,488             |
| 1,000            | 93,029             |

Go asks macOS for a full flush, which is slow. Linux servers will differ, so measure there before publishing numbers.

## What we would not do

- **Exactly-once processing.** See the summary.
- **Saving the state of a step**, such as a running total for each customer. It needs consistent snapshots of the whole
  pipeline. That is what Apache Flink is for.
- **Workflows that sleep for days or wait for a person.** Use a workflow engine, such as Temporal.

## Alternatives

| Option                                         | Why not                                                                        |
|------------------------------------------------|--------------------------------------------------------------------------------|
| Leave it to the user, as today                 | Every service writes the same fragile code.                                    |
| Save every item before every step              | Safe, but every step waits for the disk. `Through` lets the user pick the spot. |
| Use an embedded database, such as SQLite       | Less code for us, but adds a dependency to a library that has one.             |
| Snapshots of the whole pipeline                | Much more work, and only needed for the state of steps.                        |

## Steps

Each step can be released on its own.

| # | What                                                                                   | Size   | Done when                                                                                     |
|---|----------------------------------------------------------------------------------------|--------|-----------------------------------------------------------------------------------------------|
| 0 | Report late emits (built). The crash they caused was fixed before, in `813fc4e`. | Small | Late data is counted in `Stats`, also when it comes from an earlier attempt of a `Retry`. Ending the run comes with `Consume`, in step 1. |
| 1 | `Source`, `Consume`, `MaxInFlight`, `Redeliver`, counters in every step, ending a run  | Large  | Random pipelines, with failures and all ways to end a run, show no early, missing or double `Ack` or `Release`, and none hangs. The cost is measured. |
| 2 | `DeliveryOf` with an ID for each item, `MaxDeliveries`, metrics                        | Medium | The ingest example uses `Consume`, without receipts and the delete step. Events it can't price or store for now are still delivered again. |
| 3 | `Queue`, `Decode`, `Through`, codecs, a queue in memory, tests for any queue            | Medium | The queue in memory passes the tests. A copy published by `Through` has the ID of the original. |
| 4 | `diskqueue`                                                                            | Large  | It passes the same tests. Killing the process at random moments, 1000 times, loses no published item, and an item that always crashes the process ends up in `exhausted`. Full disks, failed syncs and damaged files are tested too. CI runs the tests on Linux, macOS and Windows. |

Step 1 can start from the random tests that `pipe` already has.

## Risks

- **A missed acknowledgement** keeps an item in progress for as long as the process runs, and is hard to notice. `Stats` should
  show the number of items in progress and the age of the oldest one.
- **Sources are harder to write.** They have to work after `Receive` has returned, until every item is acknowledged or released.
  The tests for queues in step 3 should cover this, and be usable by others.
- **A disk queue is easy to get almost right.** If step 4 takes too long, release without it. Steps 1 to 3 are useful on their
  own.

## Decisions

Made on 2026-12-27.

| Question                                     | Decision                                                | Reason                                                                 |
|----------------------------------------------|---------------------------------------------------------|------------------------------------------------------------------------|
| What does Glow promise?                      | "At least once".                                        | More would be false for calls to other systems.                        |
| `Consume`, or an option of `Read`?           | `Consume`.                                              | `Read` has no place for `Ack`, and the name shows which pipelines are crash-safe. |
| Where does the disk queue live?              | In this repository, as the package `diskqueue`.         | It needs no dependencies, and is compiled only by those who import it. |
| Does a late emit end the run?                | With `Consume`, if the function returned no error. Otherwise it is counted. | Data would be lost while the pipeline looks healthy. |
| Can the disk queue start without Windows?    | It could, but Windows was added before the first release. | CI runs the same crash tests there.                                   |
