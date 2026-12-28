# Run on several machines

Processes on different machines work together when they share a queue. The queue gives each message to one of them, and delivers
it again if that one crashes. Glow has nothing to set up for this, and the processes don't know each other.

You need a queue that several machines can reach. See how to [bring your own](queues.md#bring-your-own-queue). `memqueue` and
`diskqueue` work only inside one process.

## Run copies of a service

Start the same program several times. If it reads with `Consume`, that is all:

```go
orders, unreadable := pipe.Decode(pipe.Consume(p, queue), pipe.JSON[Order]())
```

This is the right answer for most services. Add copies when messages wait too long in the queue, and remove them when there is
not enough to do. What is different from a single process:

- **Limits are for each process.** With `Rate(50, time.Second)`, ten copies make up to 500 calls per second. Divide the limit by the
  largest number of copies.
- **Batches are smaller.** Items of one customer go to different copies, so `BatchBy` has fewer items for each key.
- **There is no order** between items in different processes.
- **Slow work needs a low `MaxInFlight`.** A process takes up to 1000 messages by default. If each one takes a minute, the first copy
  keeps them all while the others have nothing to do. A good start is twice the number of replicas of the slow step.
- **`Collect` and `Count` cover one process**, and so does `Stats`. Let your metrics system add them up.

## Use different programs for different steps

If one step needs other machines than the rest, such as a GPU, make it a program of its own. The first program ends by
publishing, and the second one starts with `Consume`:

```go
// Program 1, on machines with a GPU
recordings, unreadable := pipe.Decode(pipe.Consume(p, uploads, pipe.MaxInFlight(8)), pipe.JSON[Recording]())
transcripts := recordings.Map(speechToText, pipe.Key("transcribe"), pipe.Replicas(4))
messages := transcripts.Map(toMessage, pipe.Key("encode"))
pipe.Batch(messages, 100, 20*time.Millisecond).Capture(func(ctx context.Context, batch []pipe.Message) error {
	return texts.Publish(ctx, batch...)
}, pipe.Retry(5, backoff))

// Program 2, on any machine
transcripts, unreadable := pipe.Decode(pipe.Consume(p, texts), pipe.JSON[Transcript]())
```

A recording is acknowledged once its transcript is in the next queue. So it is always in at least one of them, and nothing is
lost when a process crashes in between. But it can be in both, so **give the message the ID of the item**:

```go
func toMessage(ctx context.Context, t Transcript, emit pipe.Emit[pipe.Message]) error {
	m, err := pipe.NewMessage(ctx, pipe.JSON[Transcript](), t)
	if err != nil {
		return err
	}
	emit(m)
	return nil
}
```

`NewMessage` uses the ID of the item that the function is processing. Then a recording that is transcribed twice makes two messages with the same ID, and the second program can use that as the key
of an insert. Do this before the `Batch`, because a batch has no ID.

The [complete example](../examples/workers/README.md) runs both programs in five processes, and kills one of them.

`Through` does the same inside one program. It both publishes and receives, so use it when the same machines run both halves.

## Stop and deploy

- **Stop gracefully.** With `StopOnDone` and `StopGracetime`, a process finishes what it has begun. What is left goes back to the queue
  right away, and other copies take it. After a crash, that happens only when the timeout of the queue is over.
- **Old and new versions run together** for a while during a deploy, see the next section.
- **Keep the keys of steps** that make items. They are a part of the IDs, so with a new key, an item that is processed again looks like
  another one.

### Change what is in the messages

JSON ignores fields it doesn't know. So an old process that reads a new message loses the new fields, without an error. Give your
messages a version to prevent that:

```go
// writes version 2, reads 2 and 1
codec := pipe.Versions(pipe.JSON[Order](), "2", "1")

orders, unreadable := pipe.Decode(messages, codec)
```

`Through` and `NewMessage` put the version into a header. `Decode` returns messages with another version as unreadable, with
`ErrVersion`. Such a message is fine, but too new for this process, so give it back:

```go
tooNew := func(f pipe.Failed[pipe.Message]) bool { return errors.Is(f.Err, pipe.ErrVersion) }
unreadable.Filter(tooNew).Redeliver(pipe.Exponential(time.Second, time.Minute)) // a new process will get it
unreadable.Filter(not(tooNew)).Capture(reject)                                 // not returns the opposite
```

- **To avoid the detour, deploy twice**: first processes that read both versions, then ones that write the new one.
- **Use `MaxDeliveries` before `Decode`**, so that a message isn't delivered forever if no new process comes.
- **Messages without a version are decoded**, so you can add versions later. But a process that doesn't use `Versions` yet ignores
  them, so add them before you need them.

## Follow an item

The headers of a message carry what belongs to an item but not to its data, such as a trace. `HeadersOf(ctx)` returns them in any
function that processes a single item, and in middleware:

```go
glow.Middleware(func(node string, next glow.NodeFunc) glow.NodeFunc {
	return func(ctx context.Context, data any, emit func(any)) error {
		ctx, end := startSpan(ctx, node, pipe.HeadersOf(ctx)["traceparent"]) // your tracing library
		defer end()
		return next(ctx, data, emit)
	}
})
```

`Through` and `NewMessage` pass the headers on to the next queue, so a trace goes on by itself. To set others, use `WithHeaders` with
`Through`, or change `Headers` of the new message. After a `Batch` there are none, as the items come from different messages.
Names that start with `glow-` are reserved.

## How we test this

One of our tests runs three workers on two queues, and kills them and the server again and again. Every item has to be stored in
the end. Some are stored more than once, and that is expected: see how to
[handle repeated items](acknowledgements.md#handle-repeated-items).
