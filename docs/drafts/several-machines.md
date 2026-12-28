# Plan: run on several machines

Status: approved on 2026-12-27, all steps are built. Builds on [survive a crash](survive-a-crash.md), which is built.

## Summary

**Glow connects pipelines on different machines through a queue that you bring.** It would not become a cluster of its own, and it
would not know any particular queue.

You write one pipeline. Glow splits it where you put a queue, and each machine runs the parts you choose. The queue does what
queues are good at: storing items, sharing them between machines, and delivering them again when a machine dies.

## Bring your own

This rule holds for everything in this plan:

- **Glow has interfaces, tests and guides, but no adapters for products**, not even as separate modules. An adapter brings
  dependencies, and somebody has to follow the releases of the product.
- **`Queue` stays at two methods**, `Publish` and `Receive`. A feature that not every queue has is a small interface of its own,
  and an adapter implements it only if it can.
- **Glow never asks which queue it is.** It only asks whether an adapter has such an interface.

The [queue guide](../queues.md), its example and package `queuetest` exist already.

## What already works

- **Several copies of the same program** can read from one shared queue, each running the whole pipeline. That is the right
  answer for most services.
- **Different programs for different steps.** The first one ends with a `Capture` that publishes, and the second one starts with
  `Consume`.

Both only need a guide. What they don't solve:

1. **One pipeline over several machines.** With two programs, nothing checks that they fit together, and tests have to start both.
2. **Limits are per process.** Ten copies with `Rate(50, time.Second)` make 500 calls per second.
3. **Items of one key can be on different machines**, so `BatchBy` makes smaller batches.

## Parts

```go
func build(p *pipe.Pipeline, uploads, texts pipe.Queue) {
	audio, bad := pipe.Decode(pipe.Consume(p, uploads, pipe.Part("transcribe")), pipe.JSON[Audio]())
	bad.Capture(reject)

	transcripts := audio.Map(transcribe, pipe.Key("transcribe"), pipe.Replicas(4)) // needs a GPU

	results, bad := pipe.Through(transcripts, texts, pipe.JSON[Transcript](), pipe.Part("store"))
	bad.Capture(reject)
	pipe.BatchBy(results, customerOf, 100, time.Second).Capture(insert)
}
```

Every machine builds the same pipeline, and runs all of it or some parts:

```go
p.Run(ctx)                    // everything, for development and tests
p.RunParts(ctx, "transcribe") // only this part, on the machines with a GPU
```

`RunParts` is a method of its own, so `Run` keeps its signature. Programs that use `Run` through an interface go on to compile.

### What is a part?

`Through` cuts the pipeline in two. The step that publishes belongs to the part before the cut, and the step that receives to the
part after it. A part is everything that is still connected.

- **`Part(name)` names the part that starts with a step.** It is an option of `Read`, `Consume` and `Through`. For `Through`, that is
  the part after the cut. Keys can't do that, because the key of `Through` belongs to its publishing step.
- **A part can have several starts**, if their streams are merged later. One name is enough. `Run` returns an error if they have
  different names. Separate parts with the same name run together.
- **`RunParts` returns an error** for a name that doesn't exist, and for a pipeline that has a part without a name. So nobody
  forgets to run one.

### Rules

- **A part with `Read` must run on one machine only.** Every process that runs it reads the whole input. Glow can't see the other
  machines, so the guide has to say so. `Consume` has no such limit.
- **The queue between two machines must be shared.** With `memqueue` or `diskqueue`, the parts have to run in the same process. Glow
  can't check that either, because it doesn't know which queue it is.
- **Every process builds all steps**, also those it doesn't run. An adapter should connect on first use, so that a machine
  doesn't need access to queues it doesn't use.
- **`Collect` and `Count` have no result** if their part didn't run. `Result.Get` tells that apart from zero.

With queues in memory, the whole pipeline runs in one process. So tests need no servers, and still work with `testing/synctest`.

## Keys

`BatchBy` across machines makes full batches only if the items of a key are on one machine. `Through` sets the key of the message
for that:

```go
results, bad := pipe.Through(transcripts, texts, codec, pipe.PartitionBy(customerOf))
```

`Message.Key` exists already. Whether the queue does something with it is up to the adapter:

```go
// KeyedQueue is a Queue that can keep messages with the same key together.
type KeyedQueue interface {
	Queue
	// KeepsKeys reports whether messages with the same key go to one process at a time.
	KeepsKeys() bool
}
```

It returns a value because that can depend on how the queue is configured. `Run` returns an error if the pipeline uses
`PartitionBy`, and the queue doesn't have this interface or returns false.

**We promise that a key is on one machine at a time, but not an order.** A message that is delivered again comes after later ones
of the same key. And when machines come and go, keys move, so a batch can be smaller than it could be. Nothing is lost by that,
because unacknowledged items are delivered again. Whoever needs an order has to put a number into the data.

## Shared rate limits

`Rate` stays local. A new option asks a limiter that you bring:

```go
Map(fetchPrice, pipe.RateLimiter(limiter))

// Limiter decides when a call may start.
type Limiter interface {
	// Wait returns nil when the call may start, and an error if it can't find out.
	Wait(ctx context.Context) error
}
```

- **If the limiter can't be reached, the step waits** and asks again, with a growing delay. That is not an attempt, so it doesn't
  use up the retries, and healthy items don't fail. Going on without a limit could get the user blocked by the API.
- An error marked with `Permanent` ends the run, for example a wrong password.
- The time counts as `Waiting` in `Stats`. A new counter `LimiterFailed` tells an outage apart from a limit that is reached.
- Package `limitertest` checks an implementation, like `queuetest` does for queues.

## Deploying a new version

Old and new versions run at the same time during a deploy, and messages of the old version are still in the queue. So a process can
get a message that is too new for it. That message is fine, and must not be rejected:

```go
orders, unreadable := pipe.Decode(fresh, pipe.Versions(pipe.JSON[Order](), "2", "1"))

tooNew := func(f pipe.Failed[pipe.Message]) bool { return errors.Is(f.Err, pipe.ErrVersion) }
unreadable.Filter(tooNew).Redeliver(pipe.Exponential(time.Second, time.Minute)) // a new process will get it
unreadable.Filter(not(tooNew)).Capture(reject)
```

- `Versions(codec, write, alsoRead...)` returns a codec that writes version 2, and reads versions 2 and 1.
- `Through` puts the version into a header of the message. `Decode` compares it before it decodes, and fails with `ErrVersion` if it
  doesn't know the version. Messages without the header are decoded, so nothing changes for those who don't use versions.
- `NewMessage(ctx, codec, item)` does the same for messages that a function publishes on its own, so two programs can use versions too.
  It also sets the ID, and passes the headers on.
- `MaxDeliveries` still sets the message aside if no new process ever comes.

Without versions, JSON ignores fields it doesn't know, so an old process loses them silently. The guide explains the usual rule:
first deploy a version that can read the new form, then one that writes it.

The keys of steps are a part of the IDs of items, so changing them during a deploy can make copies that look like new items. The
guide has to say that too.

## Following an item

The headers of a message carry what belongs to the item but not to its data, such as a trace.

- **`HeadersOf(ctx)`** returns the headers of the message that an item comes from, in any function that processes a single item.
  It works like `DeliveryOf`. After a `Batch` there are none.
- **`Through` passes headers on**, from the message an item comes from to the one it publishes.
- **`Headers(func(ctx context.Context) map[string]string)`** is an option of `Through`, to add or replace some of them.

With these, middleware can continue a trace on the next machine, and Glow doesn't need to know about tracing. Names that start
with `glow-` are reserved, for example for the version.

`Stats` stays per process. The metrics system adds the machines up, as it does for any service. The length of the queue tells when
to add machines. You have the queue, so ask it directly, Glow doesn't need an interface for that.

## What changes for the user

- **There is no end.** A process can't know whether another one will still publish. A pipeline with a shared queue runs until it
  is stopped, and `Collect` and `Count` cover only the local process.
- **Items can come twice.** See the [guide to acknowledgements](../acknowledgements.md).
- **Items must be encoded.** Channels, functions and open files can't pass through a queue.
- **It is slower.** An item takes about a microsecond to the next step inside a process, and commonly a millisecond or more
  through a queue. Cut a pipeline where the work is much larger than that.

## What we would not do

- **Adapters for products.** See [bring your own](#bring-your-own).
- **Our own cluster**, with machines finding each other, electing a leader and moving work. That is a different and much larger
  project, and Kubernetes already does the part that users need.
- **Direct connections between nodes**, for example with gRPC. It looks simple, but a machine that dies takes its items with
  it. Solving that means building a queue.
- **Starting and stopping machines.** The platform decides that.

## How to test it

The tests need a queue that several processes share, without installing a product. A small server for tests only, in an `internal`
package, offers `diskqueue` over HTTP, with leases like a hosted queue. Its client is one more adapter, so it has to pass
`queuetest` as well. It is not meant for users. The `workers` example uses it in place of a hosted queue.

## Steps

Each step can be released on its own.

| # | What                                                              | Size   | Needs  | Done when                                                                                       |
|---|-------------------------------------------------------------------|--------|--------|-------------------------------------------------------------------------------------------------|
| 1 | Guide: copies of a service, and different programs, on one queue  | Small  |        | It is published, with an example.                                                               |
| 2 | Test server, and a test with several processes                    | Medium |        | Its client passes `queuetest`. Killing one of three processes at random, again and again, loses no item. |
| 3 | `HeadersOf`, `Headers`, `Versions`                                | Medium |        | A trace can be followed through two queues. An old and a new version run together, and no message is rejected or loses a field. |
| 4 | `RateLimiter`, `Limiter`, `limitertest`                           | Medium | Step 2 | Three processes together stay within one limit. An outage of the limiter fails no item.         |
| 5 | `Part` and `RunParts`                                             | Medium | Step 2 | The example runs as one process, and as two, with the same results.                             |
| 6 | `PartitionBy` and `KeyedQueue`                                    | Large  | Step 5 | A key is never on two machines at the same time, while machines come and go.                    |

Step 3 comes early because it changes what is in the messages. That is hard to change once people have messages in their queues.

The plan was to stop after step 5 and ask users before going on. We built step 6 anyway on 2026-12-28, together with an example that
uses PostgreSQL for the queue and the data.

## Risks

- **The interface fits only the queues we thought of.** We don't write adapters, so we depend on users to tell us. It should be
  marked as experimental until a few people have adapted different kinds of queues.
- **An adapter can be wrong in ways that lose messages.** `queuetest` has to grow with each mistake that somebody reports.
- **No user has asked for this yet.** Step 1 is a cheap way to find out.

## Decisions

Made on 2026-12-27.

| Question                                      | Decision                                             | Reason                                                              |
|-----------------------------------------------|------------------------------------------------------|---------------------------------------------------------------------|
| Does Glow know particular queues?             | No. It knows only the interface, and the docs explain how to bring your own queue. | Adapters bring dependencies and need constant care. |
| Which adapter first, and in which repository? | None.                                                | See above.                                                          |
| Are parts worth it?                           | Yes, but only after steps 1 to 4.                    | Two programs with a shared queue work today. Parts save code, and let one test cover the whole pipeline. |
| Do we promise an order for a key?             | No, only that a key is on one machine at a time.     | One stuck item would hold up all later ones of its key. A number in the data does it without that. |
