# Plan: close two gaps in the queue contract

Status: approved on 2026-12-28, all steps are built. See the [queue guide](../queues.md#bring-your-own-queue).

## Summary

| Gap                                                      | Proposal                                                   | How sure                                    |
|----------------------------------------------------------|------------------------------------------------------------|---------------------------------------------|
| `Publish` can't say which messages were not stored       | A type of error with one entry for each message            | Tried in a copy of Glow before it was built |
| A queue can't say that it has taken a message back       | A field `Context` in `Delivery`, done when that happens    | Only its cost was measured before it was built |

**Both are optional and additive.** `Queue` stays at two methods, and an adapter that does nothing works as it does today. So neither
of them has to be in before v1.0, but the first one fixes a real problem.

## Gap 1: which messages were not stored

### The problem

`Through` publishes up to 1000 messages with one call and gets one error back. It has to assume that none of them was stored, and
publishes all of them again. Hosted queues take 10 at a time and answer for each message, so usually most of them were stored.

We ran 1000 items through a simulated queue like that. Each line is one of three runs, and the others were similar:

| What fails                                        | Today                                                        | With the proposal                        |
|---------------------------------------------------|--------------------------------------------------------------|------------------------------------------|
| One message is refused for good                   | 1495 extra copies, then the run ends                         | No copies, then the run ends             |
| Each message fails with a chance of 1%, `Retry(50)` | **34,549 extra copies, and the run ends with an error**    | No copies, all 1000 are stored           |

The second line is the serious one. A large group almost never gets through as a whole, no matter how often it is repeated. An
adapter can avoid that today by sending the failed ones again by itself, but our guide doesn't say so.

### The proposal

```go
// PublishError tells which messages of a call were not stored. Return it from [Queue.Publish] if the queue knows that.
type PublishError struct {
	Errs []error // one for each message, in the same order, nil if the message is safe
}
```

An adapter fills it in while it goes through its calls:

```go
errs := make([]error, len(messages))
// ... errs[i] = err for each message that was refused
return pipe.NewPublishError(errs) // nil if all of them are nil
```

What `Through` does with it:

- **Safe messages are done.** Their items are acknowledged at once, and never published again.
- **An entry with `Permanent`** is the one to blame. The run ends as today, and the attempt counts only for that item. Nobody has to
  search for it.
- **An entry with `ErrQueueFull`** waits for room, and only these messages do.
- **Any other error** is repeated with `Retry`, only for these messages. Without `Retry`, the run ends.
- **A list of the wrong length** is a mistake in the adapter. It is treated like any other error, so nothing is lost.

`NewPublishError` exists because a nil list in a non-nil error is an easy mistake.

### What stays

A message that can never be stored still ends the run. It would be better to set it aside, but the stream for that would have to
start before the queue, and `Through` returns only streams after it. Check the size in a `TryMap` before `Through` if that can happen.

### What we rejected

- **A second return value of `Publish`**: every adapter would have to change, for something many of them don't know.
- **Smaller groups**: fewer copies, but also slower for queues that take many at once, such as a database.
- **Only a hint in the guide** that adapters should repeat failed messages by themselves: works for errors that pass, but not for
  `Permanent`, and then `Retry` and `Stats` don't see the attempts.

## Gap 2: a message that was taken back

### The problem

A queue can give a message to another process while we work on it: the lease could not be extended, the 12 hours of SQS are over, or a
partition of Kafka has moved. The adapter knows that, but can't tell anyone. In our test, a slow step went on for 900 ms after the
message was lost, and the next step stored the result. Only `Ack` noticed, and then it was too late.

This breaks no promise, as items can always be processed more than once. What it costs:

- **Work done twice**, which matters when it is slow or expensive.
- **Two processes with the same key** for longer than necessary, with `PartitionBy`.
- **Slow rebalancing with Kafka.** A process has to finish what it has from a partition before it hands that over, and nothing can make
  it hurry.

### The proposal

```go
type Delivery[T any] struct {
	// ... as today

	// Context is done when the item no longer belongs to this process, because the source has given it to another one.
	// It is optional. Glow stops working on the item then, and still calls Ack or Release.
	Context context.Context
}
```

What happens when it is done:

| Where the item is                     | What Glow does                                                                             |
|---------------------------------------|--------------------------------------------------------------------------------------------|
| Waiting for a step                    | The step skips it.                                                                         |
| In a function                         | The context of the function is done. What it returns or emits after that is dropped, an error too. |
| Waiting for a retry or a rate limit   | It stops waiting.                                                                          |
| In a batch that is being filled       | It is taken out before the batch is sent.                                                  |
| In a batch that was sent              | Nothing, as the other items still belong to us. If all of them are lost, it is like a single item. |
| Everywhere, after that                | `Release`, uncounted, once no step works on it anymore. The adapter may ignore the call.    |

- **It keeps the rule that each item gets one `Ack` or `Release`.** An adapter for Kafka can wait for these calls, and then let the
  partition go.
- **It isn't a failure.** The run goes on, and the item isn't in a stream of failed items.
- **If all the work was done already**, `Ack` is called as usual. Many queues still accept it.
- **`Stats` gets `Lost`**, the number of such items. A growing number means that the lease is too short. An error of their `Release` is not
  counted as `AckFailed`.
- **It is not a lock.** The process may be cut off from the queue and not know that it has lost the item, and a function can ignore its
  context. Changes still have to be safe to repeat.

**The cost** is small, and zero for sources that don't use it. We measured 2 ns to check, and 240 ns for a context for each call of a
function. A channel instead of a context would need a goroutine for each call, and took twice as long.

### Where it is difficult

- **Glow uses "the context of the function is done" as a sign that the run is ending**, in about twenty places. Then the work isn't counted
  as finished, and the item waits for the end of the run. A lost item has to be told apart from that everywhere, or it would be in
  progress until the end and take a place of `MaxInFlight`. That is the main risk, and what most of the tests are for.
- **One item can be in several branches.** It is released only when all of them have let go of it.
- **Branches that were done keep their results.** That is the same as after a crash.

### What we rejected

- **Doing nothing**, with a note in the guide. Good enough for SQS, where it is rare, but not for Kafka.
- **A callback** that the adapter gets from Glow: that changes `Receive`, and every adapter with it.
- **A special error of `Ack`**: it comes too late, that is the problem.

## Queues that would use it

| Queue                      | `PublishError`                                   | `Context`                                   |
|----------------------------|--------------------------------------------------|---------------------------------------------|
| `memqueue`, `diskqueue`    | No, a call stores all or nothing                 | No, nobody else can get the message         |
| `examples/ownqueue`        | Yes, the guide explains it with that code        | Yes, the same                               |
| `examples/postgres`        | No, a call stores all or nothing                 | Yes, when a lease can't be extended in time |
| Amazon SQS                 | Yes                                              | Yes                                         |

## Steps

Each one ends with something that works, and is committed only when you say so.

1. **`PublishError`** in `Through`, with tests: safe ones never repeated, only the right item blamed, full for some, a wrong length,
   stopping in between. The random tests get a queue that fails for single messages.
2. **`Context` for single items**: skipping, functions, retries and limits, several branches, `Lost` in `Stats` and on the dashboard.
3. **`Context` in batches**, and random tests in which items are lost all the time. They check that every item is settled once, and
   that nothing stays in progress.
4. **`ownqueue`, `postgres`, the queue guide and the changelog.** `queuetest` can't lose a message on request, so the guide says how to
   test that part.

Step 1 is useful alone. Steps 2 and 3 belong together.

## What came out differently

- **A message that waits for a retry in `Through`** is looked at only when the delay is over, before it is published again. A call of
  `Publish` in progress isn't cut short.
- **`Take` counts an item that is lost later**, so fewer items than asked for can arrive at the end.
- **`Lost` also counts an item whose `Ack` has failed** after the source took it back. If `Ack` still works, the item is not lost.
