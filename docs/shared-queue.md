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
  largest number of copies, or [share a limit](rate-limiting.md#share-a-limit-between-processes).
- **Batches are smaller.** Items of one customer go to different copies, so `BatchBy` has fewer items for each key. You can
  [keep them together](#keep-items-with-the-same-key-together).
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

`NewMessage` uses the ID of the item that the function is processing. Then a recording that is transcribed twice makes two
messages with the same ID, and the second program can use that as the key
of an insert. Do this before the `Batch`, because a batch has no ID.

The [complete example](../examples/workers/README.md) runs both programs in five processes, and kills one of them.

## Run parts of one pipeline

With two programs, nobody checks that they fit together, and a test has to start both. Instead, you can write one pipeline that
`Through` cuts into parts, and choose which parts a process runs:

```go
func newPipeline(uploads, texts pipe.Queue) *pipe.Pipeline {
	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second))
	recordings, unreadable := pipe.Decode(pipe.Consume(p, uploads, pipe.Part("transcribe")), pipe.JSON[Recording]())
	unreadable.Capture(reject)
	made := recordings.Map(speechToText, pipe.Key("transcribe"), pipe.Replicas(4))

	transcripts, unreadable := pipe.Through(made, texts, pipe.JSON[Transcript](), pipe.Part("store"))
	unreadable.Capture(reject)
	transcripts.Capture(store)
	return p
}
```

```go
p.Run(ctx)                    // everything, for development and tests
p.RunParts(ctx, "transcribe") // only this part, on the machines with a GPU
```

A part is everything that is still connected after the cut. `Part` names the part that starts with a `Read`, a `Consume` or a
`Through`. For `Through`, that is the part that receives from the queue. All parts need a name before you can use `RunParts`, so
that none is forgotten.

- **A part that starts with `Read` should run in one process only.** Each process that runs it reads the whole input. `Consume` and
  `Through` have no such limit.
- **The queues must be shared.** With `memqueue` or `diskqueue`, all parts have to run in the same process. Glow can't check that.
- **Every process builds all the steps**, so it gets all the queues. Let your adapter connect when it is used, and a machine doesn't
  need access to the others.
- **`Collect` and `Count` have no result** if their part didn't run. `Get` tells that apart from zero.

In a test, use `memqueue` and `Run`, and the whole pipeline runs in one process without a server. The
[parts example](../examples/parts/README.md) runs a pipeline both ways and compares the results.

## Keep items with the same key together

Normally, the orders of one customer go to any process. That makes small batches, and two processes can change the same customer at
the same time. `PartitionBy` keeps items with the same key in one process at a time:

```go
saved, unreadable := pipe.Through(orders, queue, codec, pipe.PartitionBy(customerOf))
batches := pipe.BatchBy(saved, customerOf, 100, time.Second)
```

It only puts the key into the message, and the queue does the rest. So the queue has to be a `KeyedQueue`, and `Run` returns an error
if it isn't. See how to [add that to your queue](queues.md#keep-keys-together). To publish such messages from your own function, set
`Key` of the message.

- **A key can move.** It stays with a process while that one has a message with the key in progress. After that, or after a crash, it
  can go to another one.
- **There is no order**, even if the queue has one, such as a FIFO queue. An item that is delivered again comes after later ones of the same key. If
  you need an order, put a number into the data.
- **It is not a lock.** A process that was cut off from the queue for longer than its timeout can still be working when the key has
  moved. If the queue notices, it can [tell the pipeline to stop](queues.md#3-keep-messages-while-they-are-in-progress), but
  there is no guarantee. Go on to make changes safe to repeat.
- **It is for one process, not one function.** With `Replicas`, several calls can work on the same key. `BatchBy` without `Replicas`
  brings its items together again.
- **A key with a lot of items stays with one process**, and the others can't help with it.
- **The queue decides how many messages of a key it hands out at once.** If that is only one, `BatchBy` waits in vain for more. FIFO queues in Amazon
  SQS hand out 10, so use that as the size, and a short time.
- **`Redeliver` can hold up the whole key.** Many queues deliver no other message of the key until the delay is over.

The [PostgreSQL example](../examples/postgres/README.md) makes about half as many batches this way. The
[example with Amazon SQS](../examples/sqs/README.md) does the same with a FIFO queue, and the
[example with Kafka](../examples/kafka/README.md) with partitions.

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
- **Use `MaxDeliveries` before `Decode`**, so that a message isn't delivered forever if no new process comes. Leave out `Uncounted`
  here, so that these deliveries count.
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

`Through` and `NewMessage` pass the headers on to the next queue, so a trace goes on by itself. To set others, use `Headers` with
`Through`, or change `Headers` of the new message. After a `Batch` there are none, as the items come from different messages.
Names that start with `glow-` are reserved.

## How we test this

One of our tests runs three workers on two queues, and kills them and the server again and again. Every item has to be stored in
the end. Some are stored more than once, and that is expected: see how to
[handle repeated items](acknowledgements.md#handle-repeated-items).

Another test does the same with `PartitionBy`, and checks that no key is ever in two processes at the same time.
