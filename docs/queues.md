# Queues

A pipeline can read from any queue. Glow knows only the interface `pipe.Queue`, and package `pipe` doesn't import any
implementation. You choose the queue, and you can write your own.

| Package            | What it is for                                                                                |
|--------------------|-----------------------------------------------------------------------------------------------|
| `pipe/memqueue`    | Tests. The messages are lost with the process.                                                |
| `pipe/diskqueue`   | One process, without a server. Messages are kept on the local disk and survive a crash.       |
| Your own           | Everything else, such as a hosted queue, a message broker or a database that several machines share. |

What happens to an item once it is in a pipeline is explained in the [guide to acknowledgements](acknowledgements.md). To let
several machines share a queue, see [run on several machines](shared-queue.md).

## Bring your own queue

You need a type with two methods:

```go
type Queue interface {
	Publish(ctx context.Context, messages ...Message) error
	Receive(ctx context.Context, emit func(Delivery[Message]) bool) error
}
```

If you only read from the queue, `Receive` is enough. That makes it a `Source`, which `Consume` accepts as well.

The code below is from a [complete example](../examples/ownqueue/README.md). It adapts a service that works like most hosted
queues: you lease a message for a while, and it is delivered again unless you delete it by then. The
[example with Amazon SQS](../examples/sqs/README.md) is an adapter for a real one. It is longer, because it also groups calls, rides out outages and
keeps keys together. Kafka works differently, see [queues that store a position](#queues-that-store-a-position).

### 1. Publish

```go
func (a *Adapter) Publish(ctx context.Context, messages ...pipe.Message) error {
	var errs []error // one for each message
	for batch := range slices.Chunk(messages, maxBatch) {
		results, err := a.service.Send(ctx, batch)
		if err != nil {
			results = slices.Repeat([]error{fmt.Errorf("send: %w", err)}, len(batch)) // the whole call has failed
		}
		for _, err := range results {
			if errors.Is(err, errTooLarge) {
				err = pipe.Permanent(err) // trying again can't help
			}
			errs = append(errs, err)
		}
	}
	return pipe.NewPublishError(errs) // nil if all the errors are nil
}
```

- **Return nil only when all the messages are safe.** The item is acknowledged to its source right after that.
- **Tell which messages are not stored**, if the service does. `NewPublishError` takes one error for each message, in the same order, and
  nil for the ones that are safe. Then `Through` publishes only the others again.
- If you return any other error, all the messages of the call are published again with the same IDs, also the ones that were stored.
  That is fine for a queue that stores all or nothing, such as a database. With many small calls, it makes a lot of copies, and if messages
  fail one by one, a large group may never get through.
- Return `pipe.ErrQueueFull` when there is no room now, but may be later. `Through` waits then. Any other error ends the run,
  unless the step uses `Retry`.
- If a message can never be stored, for example because it is too large, use `pipe.Permanent(err)`. It ends the run, and the attempt counts
  only for that message. Without a `PublishError`, `Through` has to find out which one it is, by publishing smaller groups.
- Store the ID, the key, the headers and the body. If the ID is empty, set one that is never used again, such as
  `rand.Text()`.
- It is called concurrently, and must not keep the body or the headers after it has returned.

### 2. Receive

```go
func (a *Adapter) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	for {
		leases, err := a.service.Lease(ctx, maxBatch, leaseFor)
		if ctx.Err() != nil {
			return nil // told to stop, which is not an error
		}
		if err != nil {
			return fmt.Errorf("lease: %w", err)
		}
		held := make([]*held, len(leases))
		for i, l := range leases {
			held[i] = a.hold(l) // see the next step
		}
		for i, h := range held {
			if !emit(pipe.Delivery[pipe.Message]{
				Item:    h.lease.Message,
				ID:      h.lease.Message.ID,
				Attempt: h.lease.Deliveries,
				Ack:     h.ack,
				Release: h.release,
				Context: h.taken, // see the next step, too
			}) {
				// This message and the ones after it still belong to the service
				for _, h := range held[i:] {
					_ = h.release(context.WithoutCancel(ctx), pipe.Redelivery{})
				}
				return nil
			}
		}
	}
}
```

- **Return when `ctx` is done**, and when `emit` returns false. Messages that were not accepted still belong to the queue.
- `emit` waits until there is room in the pipeline, and that can take long.
- **An error ends the run**, and everything in progress goes back to its queue. That is right for errors that don't pass, such as a missing
  permission. While the service is down, try again here, with a growing delay, and write that to the log.
- That matters most if the queue counts every delivery. Each run that ends counts for all the messages in progress. If the pipeline is started
  again and again in an outage, healthy messages reach `MaxDeliveries`.
- With `Replicas`, `Receive` is called several times at once. Each message must go to only one of the callers. `Through` calls it once. If the service
  returns only a few messages with each call, make several calls at the same time, and `emit` their messages one after the other.
- **Don't ask for more while a message waits in `emit`.** Other processes can't get what you have, and may have nothing to do.
- **Other programs may use the same queue.** Pass on messages that you didn't write, and also ones that you can't read, with the raw body and an ID
  from the service. Then `Decode` returns what is unreadable. If `Receive` returned an error, one bad message would stop the service.
- Set `Attempt` if the queue counts deliveries, starting with 1. `MaxDeliveries` needs it.

### 3. Keep messages while they are in progress

**This is the part that is easy to forget.** A message is in progress until `Ack` or `Release` is called, and that can be long
after `Receive` has returned. If the queue has a timeout, extend it until then:

```go
func (a *Adapter) hold(l Lease) *held {
	ctx, cancel := context.WithCancel(context.Background()) // not the context of Receive
	taken, lost := context.WithCancel(context.Background())
	h := &held{service: a.service, lease: l, taken: taken, stop: cancel}
	h.stopped.Go(func() {
		defer lost()                      // when we let go of the message, it makes no difference anymore
		until := time.Now().Add(leaseFor) // the end of the lease
		ticker := time.NewTicker(leaseFor / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				begin := time.Now()
				err := h.service.Extend(ctx, l.Receipt, leaseFor)
				switch {
				case err == nil:
					until = begin.Add(leaseFor)
				case errors.Is(err, errReceipt) || time.Now().After(until):
					return // somebody else has the message, or can get it
				}
				// Otherwise, there is time for a few more tries
			}
		}
	})
	return h
}
```

If the process crashes, nobody extends the lease, and the message is delivered again. That is what makes the pipeline safe.

**A lease can also end while the process is alive**, for example because it was cut off from the service for too long. Then another process
may have the message. `Context` of the delivery tells that to the pipeline: when it is done, steps skip the message, and the context of a
function that is working on it is done.

- It is optional. Without it, the pipeline finishes its work, and only `Ack` fails.
- One of `Ack` and `Release` is still called, once the pipeline has let go of the message. It may return an error, that is expected.
- `Lost` in `Stats` counts these messages. If that happens often, the timeout of the queue is too short.
- Don't use it to stop work for other reasons. `Receive` returns for that.
- It is not a lock. Changes still have to be safe to repeat.

`queuetest` can't take a message back, so test this yourself. The [example](../examples/ownqueue/adapter_test.go) has a test for it.

### 4. Ack and Release

```go
func (h *held) ack(ctx context.Context) error {
	defer h.letGo() // stops extending the lease, but not earlier, as Delete can take longer than the lease
	return h.service.Delete(ctx, h.lease.Receipt)
}

func (h *held) release(ctx context.Context, r pipe.Redelivery) error {
	h.letGo() // earlier here, so that the last call of Extend doesn't undo this one
	return h.service.Extend(ctx, h.lease.Receipt, r.After)
}
```

- Exactly one of them is called, once for each accepted message, and before `Run` returns. Don't close the connection before.
- Calls are concurrent. If the service accepts many messages at once, you can group them.
- If a call returns an error, it is counted as `AckFailed` in `Stats`. The message has to be delivered again then.
- `After` and `Uncounted` are requests. If your queue can't wait, or counts every delivery, ignore them.
- **`Release` must not wait for other messages.** The message keeps its place of `MaxInFlight` until the call returns, and the others may need that
  place to get into the pipeline. Then nothing moves anymore.

### 5. Test it

```go
func TestAdapter(t *testing.T) {
	queuetest.Run(t, func(t *testing.T) pipe.Queue { return newEmptyQueue(t) })
}
```

Package `queuetest` checks everything above that can be checked from outside, also with a pipeline that fails and stops again
and again. Each test needs an empty queue. Use a timeout of at least a few seconds for messages in progress.

### Keep keys together

This is optional. `Message.Key` groups messages that belong together, such as the ones of a customer. If your queue can keep a group
in one process at a time, tell so with one more method, and it can be used with
[`PartitionBy`](shared-queue.md#keep-items-with-the-same-key-together):

```go
func (a *Adapter) KeepsKeys() bool { return true }
```

- **While a message with a key is in progress in one process, no other process may get one with that key.** Partitions of a log and
  message groups of a hosted queue work like that. Use the key to choose the partition or the group.
- One value of your type stands for one process, no matter how many times its `Receive` is called.
- Messages with an empty key don't belong together.
- Return false if it depends on the configuration, and the queue is not set up for it. The method is called while the pipeline is
  built, so it should not need a connection.
- When a process crashes, its keys have to become free, together with its messages.

**If the queue has a lease for each message, and not for the key**, two things can give a key away too early. Hosted queues with message groups work like
that:

- **One message is released while others with the key are in progress.** Many queues then deliver it to the next process that asks. So only note the
  release, go on to extend the lease, and return. When the last message of the key is done, give back all the noted ones. If it is
  acknowledged, wait until it is deleted first.
- **The lease of one message ends.** The next process gets the key with it, so end the `Context` of all the messages with the key.

The [example with Amazon SQS](../examples/sqs/queue.go) does both. In such a queue, a delay usually holds up the whole key: with
`Redeliver`, the other items of a customer wait as well.

Test it too. Each call of the inner function connects as another process:

```go
func TestKeys(t *testing.T) {
	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
		name := newEmptyQueue(t)
		return func() pipe.KeyedQueue { return connect(name) }
	})
}
```

`memqueue` and `diskqueue` keep keys together as well, because they work only inside one process.

### Other kinds of queues

- **A queue that acknowledges a position, not a message**, such as a partition of a log. Remember which messages are done, and
  move the position only up to the first one that isn't. This needs more than the other kinds, see
  [below](#queues-that-store-a-position).
- **A database table.** Mark a row with the time until which it is leased, in the same statement that selects it, so that two
  processes can't get the same one. Deleting the row is `Ack`. The [PostgreSQL example](../examples/postgres/README.md) does that.
- **A queue that deletes a message when it is delivered.** It can't be used without losing messages in a crash.

### Queues that store a position

Kafka and similar systems split a queue into partitions. Each partition belongs to one process at a time, and the system stores one number for
it: everything before this position is done. The [example with Kafka](../examples/kafka/README.md) shows an adapter for that. If you write your
own, these are the main points:

- **Store a note with the position.** A pipeline finishes messages in any order, and one slow message holds back the position. With only the
  position, a crash repeats everything after it. So also store which of the later messages are not done, and how often each of them was
  delivered. Kafka has room for a short text with each position.
- **Store the note before messages go into the pipeline.** Then a message that crashes the process is counted, and `MaxDeliveries` and
  `Uncounted` work.
- **`Ack` must not wait until the position moves**, as that can take as long as the slowest message. Note that the message is done, and store that
  a moment later. Wait for it only with the last `Ack` or `Release` of a run. What was done since the last time is done again after a crash.
- **To release a message, keep it in the adapter**, and `emit` it again when `After` is over.
- **Limit how much is open.** Released messages that wait don't count for `MaxInFlight`, and the note has limited room. Stop reading a
  partition when it has too many messages that are not done.
- **All calls of `Receive` share one member of the group.** With one for each call, they take partitions from each other. Leave the group when
  no call is left and the last message is settled.
- **When a partition moves to another process**, hand out nothing more from it, and give the messages in progress a few seconds. Then end their
  `Context`, wait until all of them are settled, store the position, and only then let the partition go.
- **Watch the connection with your own clock.** A process that is cut off isn't told that others have its partitions. End the `Context` of its
  messages when no heartbeat was answered for most of the session. Allow for times when the client sends none, such as while processes join.

These mistakes are easy to make, and hard to find:

- **The last store cancels the one before it, or overtakes it.** Then the last messages are done again, or the position goes back. Let one call at a
  time store, and let it finish.
- **The old note is forgotten.** After a restart, the first store must still contain what the note said about messages that have not arrived
  yet.
- **A message is in two lists**, for example handed out and also waiting. Keep the state of each message in one place.
- **A partition stays paused forever.** After a restart, the note can say that too much is open, although none of it has arrived yet. If the partition
  is paused because of that, the messages never come. Count only the ones that are here.

`queuetest` finds only some of them. Also test the state of a partition without a server, with many random orders and restarts, as in
[state_test.go](../examples/kafka/state_test.go), and kill real processes, as in [kill_test.go](../examples/kafka/kill_test.go).

## Keep messages on the local disk

```go
queue, err := diskqueue.Open("/var/lib/orders", diskqueue.MaxBytes(10<<30))
if err != nil {
	return err
}
defer queue.Close() // after Run has returned
```

`diskqueue` needs no server and no other packages. Use it when your program receives something that nobody can send again, such as
an HTTP request, or to keep the result of an expensive step with `Through`.

- **A message is safe when `Publish` returns nil.** It survives a crash of the process and of the machine, but not the loss of
  the disk.
- **Publish many messages at once, or from many goroutines.** Each call waits until the disk has stored the data, and calls made
  at the same time share that wait. On an Apple M1 Max we measured about 200 messages per second one by one, and 100,000 in
  groups of 1000. `Through` groups them for you.
- **One process at a time.** `Open` returns `ErrInUse` otherwise.
- **Linux, macOS and Windows**, and only on a local disk. On other systems, `Open` returns an error. After a loss of power,
  Windows gives weaker guarantees for the names of new files, so prefer Linux or macOS where that matters.
- Space is limited with `MaxBytes`. `Publish` returns `pipe.ErrQueueFull` at once when there is none.
- Memory is used for every message in the queue, about 100 bytes, but not for its content.

**When the disk fails** to store data, all calls return `ErrFailed` until the queue is opened again. **When stored data is
damaged**, `Open` returns a `DamagedError` with the place. The option `SkipDamaged` goes on without the damaged messages, reports
them, and keeps a copy of the file. Damage in the last group of messages looks the same as a crash while writing, so these
messages are dropped without an error.

## Design notes

- **The interfaces for queues are new in v0.5.0, and may still change before v1.0**, if they turn out not to fit some kind of queue.
  If yours is one of them, please open an issue. The changelog lists every change, and `queuetest` shows if your queue still fits.
- **Glow has no adapters for particular products.** They would bring their dependencies, and somebody would have to follow the
  releases of each product. The interface is small enough to write one yourself.
- **The interface has only what every queue can do.** Anything a queue may not support is a request, not a requirement.
