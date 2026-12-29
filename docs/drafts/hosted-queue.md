# Plan: an example with a hosted queue

Status: written on 2026-12-28, approved on the same day. Steps 0 to 3 are done, see [the results](#results-of-step-0). Statements about SQS, Kafka and their
clients are from their documentation. The ones about ElasticMQ were tried with version 1.7.1.

## Summary

**Build `examples/sqs`: a service on Amazon SQS, with an adapter that others can copy.** Its tests run against ElasticMQ, a local
server with the same API, so nobody needs an AWS account.

It has two purposes:

1. **Show it.** Hosted queues are what most services use, and we have no example for one.
2. **Find out if `pipe.Queue` fits**, before v1.0 makes it permanent. So far it was tried only with queues that we wrote ourselves.

Glow itself gets no adapter and no dependency. The AWS SDK is only in the `go.mod` of the example, like the driver in
`examples/postgres`.

## Why SQS and not Kafka

| What the contract needs       | SQS                                        | Kafka, consumer group              | Kafka, share group                       |
|-------------------------------|--------------------------------------------|------------------------------------|------------------------------------------|
| Acknowledge one message       | Yes                                        | No, only a position                | Yes                                      |
| Keep it while in progress     | Yes, up to 12 hours                        | Not needed, the partition is owned | Yes, since Kafka 4.2                     |
| Give it back                  | Yes                                        | The adapter has to do it           | Yes                                      |
| Give it back later            | Yes, whole seconds                         | The adapter has to do it           | No                                       |
| Count deliveries              | Yes, all of them                           | No                                 | Yes, all of them                         |
| Keep keys in one process      | FIFO queues                                | Yes, by partition                  | No                                       |

SQS fits the contract well, but the rules for keys, leases and grouped calls take code. So the adapter will be clearly longer than the one for
PostgreSQL, which has about 300 lines. Kafka is the harder test of the contract, and its adapter would be longer still. See [Kafka](#kafka-later).

**Share groups look like the better way to use Kafka, but the Go client gets in the way.** `franz-go` supports them. But it accepts
every record that isn't acknowledged yet when the program asks for more. A pipeline asks for more while others are in progress, so
a crash would lose them.

Kafka also sets a record aside after 5 deliveries by default, and `Uncounted` can't prevent that. So
an outage of a database could lose items that go through `Redeliver`.

## What the example does

It is like `examples/postgres`: usage events come in, get a price, go through a second queue with `PartitionBy`, and are stored in
batches. Three processes run it, one of them is killed, and the result is checked.

What is different:

- **The first queue is a standard one, the second one is FIFO**, because of the keys.
- **The store is in the main process**, and the others reach it over HTTP, as in `examples/workers`. It has the prices, ignores events that
  it has already, and forgets everything when it ends. A database would hide what the example is about.
- **The end is when the store has every event**, stored or rejected. SQS knows only roughly how many messages it has, so it can't tell when a
  queue is empty. If the events don't arrive in time, the example fails.
- **2,000 events instead of 10,000**, as each call returns 10 at most. It should take 10 seconds or more, as the messages of the
  killed process come again only after their lease.
- **Batches have up to 10 events**, and wait for a short time, see the second surprise below.
- **`MaxDeliveries` is 100, and the delay of `Redeliver` grows to a minute.** SQS counts every delivery, so `Uncounted` has no effect. With the
  numbers of the PostgreSQL example, an outage of a few minutes would reject healthy events. With these, it takes about an hour. The price is
  that an event that crashes the process can do so 100 times.
- **The end has an order**, also after `Ctrl+C`: first the main process stops the others and waits for them, and only then it closes the store and
  deletes the queues. The others still need both while they finish.
- **The lease is 5 seconds**, so that the events of the killed process come again soon.

`-serve <port>` shows the dashboard, with links between the processes, as in the other examples.

Files: `queue.go` (the adapter, to copy), `queue_test.go`, `service.go`, `store.go`, `main.go`, `compose.yaml`, `README.md`, `go.mod`.

### It must not touch an AWS account by accident

The SDK finds the credentials on the machine by itself, and without an endpoint it calls AWS. So:

- **The example and the tests need `SQS_ENDPOINT`**, and do nothing without it. The value `aws` means the real service.
- **With any other endpoint, they use made-up credentials and a fixed region**, so real ones are never sent to it.
- **They create their own queues, and delete them at the end**, also after a failure and after `Ctrl+C`. The context of the program is done by
  then, so deleting has one of its own, with a time limit. Names start with `glow-example-` or `glow-test-` and have a
  random part, because SQS doesn't allow the name of a deleted queue again for a minute. After a crash, queues can be left, and the README
  says how to find them.
- The tests need about 30 queues, a new one for each test of `queuetest`.

## The adapter

```go
// NewQueue doesn't connect. The queue keeps keys together if its name ends with .fifo.
// The lease must be in whole seconds, at least 5 seconds and at most 1 hour.
func NewQueue(client *sqs.Client, url string, lease time.Duration) (*Queue, error)
```

SQS knows only whole seconds, so another lease is an error, and isn't rounded. The README recommends 30 seconds or more for real use, so that a slow
network or a busy machine doesn't look like a crash.

It doesn't create queues. The example does that in `main.go`, as in most companies it is done elsewhere.

### What is in a message

- **The whole message goes into the body, as JSON.** SQS refuses an empty body, and characters that are not allowed in XML. An ID can
  have any characters, too. So the ID, the key, the headers and the body travel together, and the body is Base64 inside of that.
  That makes it a third larger, so the body of a message can have about 780 KB.
- **An ID, a key or a header that is not valid UTF-8 is refused** with `pipe.Permanent`. JSON would replace the bad bytes without an error. Then two
  IDs could become the same one, and a FIFO queue would drop the second message.
- **A message attribute marks it as ours.** Many queues have messages from other programs, or from AWS itself, such as events of S3. Without
  the mark, a message is passed on as it is: the body, the ID that SQS has given it, its group as the key, and its text attributes as headers.
- **A marked message that can't be read** is passed on in the same way. Then `Decode` returns it as unreadable. It must not end `Receive`, or
  one bad message would stop the service.

### Publish

- **Each call has up to 10 messages and up to 1 MiB in total**, whatever comes first. A few calls run at the same time. `Through` publishes
  up to 1000 messages at once, and that would be 100 calls one after the other.
- **It returns `NewPublishError` with the answer for each message.** A call can succeed for some messages and fail for others, without an error
  from the SDK. Repeating the failed ones is up to `Retry`, so the adapter doesn't do it.
- **When a call fails as a whole, no more calls are started**, and the messages that were not sent get the same error. Otherwise, it would take very
  long to fail while SQS is down: 100 calls, each of them tried up to 3 times by the SDK, with waits of up to 20 seconds, and all of that again
  for each `Retry`. The case of the next point is the exception.
- **A message that is too large gets `pipe.Permanent`**, before it is sent if it has more than 1 MiB. The limit of a queue can be lower, so the
  same goes for the answer of SQS. If SQS refuses a whole call because a message is too large or not valid, its messages are sent one by
  one to find it. That doesn't happen after other errors, such as a missing permission, as it would only make ten times as many calls.
- **FIFO queues need two more values.** The group is a hash of the key, or of the ID if there is no key, so that these messages don't
  wait for each other. Each kind has a prefix of its own before it is hashed, so that the ID `a17` and the key `a17` are different groups. The
  deduplication ID is a hash of the ID. Hashes, because SQS allows only 128 plain characters.

### Receive

- **Ask for up to 10 messages, and wait up to 1 second for them.** SQS allows 20 seconds, which means fewer calls and lower costs. But
  the pipeline can't stop during a call: if we cancel it, SQS may have handed out messages that never reach us, and they are
  hidden until the lease is over. It is a constant at the top of the file, with this explanation.
- **Up to 4 calls at the same time while there is a lot to do**, and only one while the queue is empty. `Through` calls `Receive` once,
  whatever its `Replicas` are, so with one call at a time, the second queue would be the slowest part. All of them use the same `emit`,
  one after the other.
- **No new call while a message waits to get into the pipeline.** What we have received is hidden from the other processes, and they would have
  nothing to do meanwhile. So at most 40 messages wait here, in addition to `MaxInFlight`, and usually none.
- **A new `ReceiveRequestAttemptId` for each call to a FIFO queue.** If the answer gets lost, the SDK tries again with the same one, and gets the
  same messages. Otherwise their groups would be blocked until the lease is over.
- **Short outages**: the SDK tries again by itself, but a call with all its tries may take at most half of the lease. So the pipeline can
  still stop, and messages are never lost already when they arrive. After that, `Receive`
  returns the error, the run ends, and the example starts it again as the PostgreSQL one does.
- `Attempt` is `ApproximateReceiveCount`.

### In progress

- **One goroutine extends all leases**, 10 in a call, every quarter of the lease. That includes messages that wait to get into the pipeline.
- **An extension is cut to what is left of the 12 hours** since the message was received, as SQS refuses to go beyond. Otherwise, the last ones would
  fail, and the message would be lost a whole lease too early.
- **A call may take at most a quarter of the lease**, with all its tries, and several run at the same time if there are many messages. One call
  that hangs must not hold up the others until their leases are over.
- **A lease counts from just before the call** that has received or extended the message. SQS counts from a little later, so we never think
  that a message is ours for too long.
- **It reads the answer for each message.** If SQS says that a message isn't ours anymore, or its lease has ended without an answer, the
  `Context` of its delivery ends.
- **In a FIFO queue, all the messages of a group are lost together.** If one of them can go to another process, that one has the key too.
  So the `Context` of all of them ends, and nobody extends them anymore.

### Ack and Release

- **Acks are grouped**: what arrives within a few milliseconds goes into one call, up to 10. Each call of `Ack` waits for its own
  result, and the lease is extended until then.
- **`Release` first waits for a call that is extending the same message.** That call could hide the message again otherwise.
- **`Release` in a FIFO queue only makes a note, unless the message is the last one of its group here.** The last one, no matter if it is
  acknowledged or released, gives all the noted ones back. Until then, their leases are extended. Otherwise, SQS could give a message to
  another process while this one still works on others with the same key. ElasticMQ does that if it is the oldest message of the group,
  and the documentation of AWS leaves it open. `KeepsKeys` would be wrong then.
- **The order matters when the last message is done.** First its own delete has to finish, if it is acknowledged. Then the adapter closes its record
  of the group, and only then it gives the noted messages back. This process can receive them again right away, and they need a new
  record. For the same reason, everything is kept by receipt and not by ID.
- **`Release` must not wait for the others.** We tried that with a simulated queue, and the pipeline hung. The waiting messages took all the places
  of `MaxInFlight`, and the ones they waited for never got in. It also hung when a step failed. The price of not waiting is that an error of
  the later call isn't in `Stats`. The message comes again after its lease then.
- **Messages that the pipeline didn't accept** are noted in the same way, so that `Receive` can return.
- **It sets the lease to `After`**, in whole seconds, rounded up. The time since the note is subtracted. SQS counts the 12 hours from when
  the message was received, and refuses to go beyond, so `After` is cut to what is left of them.
- **These calls are grouped like acks.** A FIFO queue allows 300 calls of each kind per second unless it is set to high throughput, and in an outage,
  everything is released.
- **`Uncounted` is ignored**, because SQS counts every delivery. The contract allows that.

## What the README has to say

These surprise people, and most of them are not specific to our adapter:

1. **Glow doesn't keep the order, not even with a FIFO queue.** It publishes with several calls at the same time, and an item that is delivered
   again comes after later ones. A FIFO queue is used here only to keep keys in one process. If you need an order, put a number into the
   data.
2. **`BatchBy` gets at most 10 items of a key at a time.** A FIFO queue hands out no more of a group until the ones before are done.
   With a size of 100, every batch waits until its time is up, and with a second to wait, a key gets 10 items per second at best. Use a
   size of 10 or less, and a short time.
3. **`Redeliver` holds up the whole key** in a FIFO queue, not only the item: for the delay, and until the others of the key are done.
4. **Within 5 minutes, a FIFO queue drops a message with an ID it has seen**, and reports success, even if the first one is done and
   deleted. That is fine for copies, and wrong for a new message with an old ID. It also means that you can't publish an item again
   right after it was set aside, unless it gets another ID.
5. **Every delivery counts for `MaxDeliveries`**, also with `Uncounted`, and when a process is stopped. Set it high enough for the longest
   outage. The same goes for a dead-letter queue of SQS. Use one of the two.
6. **An item can be in progress for 12 hours at most.** Then it can go to another process, and this one stops working on it.
7. **`Ack` can succeed although the message comes again.** With the receipt of an earlier delivery, SQS may report success without deleting it.
   So the number of lost items in `Stats` can be too low. Changes have to be safe to repeat anyway.
8. **Messages are deleted after 4 days** unless the queue is configured otherwise. The most is 14 days. `Release` doesn't start the time again.
9. **What costs money**: calls, also when the queue is empty, and each 64 KB of a call counts as one more. With 1 second to wait, an empty queue
   takes up to 2.6 million calls a month for each `Receive`. Extending 1000 messages in progress every 7.5 seconds takes about 35 million. So use
   a low `MaxInFlight`, and a lease that isn't much shorter than the work.
10. **Permissions**: the program needs to send, receive, delete, and change the visibility of messages. Only the example and the tests also need
   to create and delete queues. A queue with a key of its own for encryption needs permissions for that key, too.

## Tests

- `queuetest.Run` with a standard and a FIFO queue, `queuetest.RunKeyed` with a FIFO queue.
- **The oldest message of a key is released while others are in progress**, and another process must not get any of them. The same when
  one of them is lost.
- **Everything is released again and again with a low `MaxInFlight`**, and a step fails while messages of a key wait. The pipeline must not
  hang, and all of them must come again.
- **A process that is busy leaves the messages to others.**
- **A process gets the messages back that it has just released**, while the last delete of the group is slow.
- **SQS is down**: `Publish` of 1000 messages fails after a few calls, and names all of them as not stored.
- **A call that extends leases hangs**, and the other messages stay ours.
- **The 12 hours are almost over**, with simulated time: extensions and `After` are cut, and then the `Context` ends.
- **Bad values**: a lease with half a second or of 2 hours, and text that is not valid UTF-8.
- **Messages from other programs**, and marked ones that can't be read.
- Tests of the adapter with a fake HTTP server, for what ElasticMQ doesn't do on request: a call that fails for some messages, a slow
  delete, a call that extends a message while it is released, an answer to `Receive` that gets lost, a queue with a lower limit for the size.
- One test for each of the surprises 2 to 4, so that the README stays true.
- **Without `SQS_ENDPOINT`, nothing is called.** With one, the requests have the made-up credentials.
- Planted mistakes, as before: no extending, answers not read for each message, groups mixed up, a noted message that is given back too early or
  never, a record of a group that is used again.
- **CI** gets ElasticMQ as a service in the job "Examples", and a step of its own that runs the example to its end. `run.sh` isn't enough: it tells
  an example to stop after 3 seconds, and then the result isn't checked.
- `run.sh` skips examples with a `compose.yaml` if `DATABASE_URL` is not set,
  so it has to learn which example needs which variable. The image may have no tool for a health check, so the tests wait until the server
  answers.

**What this can't show:** ElasticMQ is not SQS. Its rules for groups, its limits and its timing can differ. For example, it refuses an old
receipt, where SQS may report success. Only a run against AWS tells, and that needs an account. `SQS_ENDPOINT=aws` starts the tests
with the credentials of the machine. Two things to know before that:

- **`queuetest` waits 20 seconds for each step**, and one test acknowledges its messages one after the other. From far away, that can take longer.
  It would need an option for the time, which is a small addition to the package.
- **A standard queue may deliver a message twice at any time.** That is rare, but some tests would fail then.

## Does the contract fit?

Two gaps were found while writing this plan, and they are [closed](queue-contract.md) since 2026-12-28: `PublishError` tells which
messages were not stored, and `Delivery.Context` tells that a message was taken back. The adapter is the first one for a hosted queue that
uses them.

What is left to answer, in the queue guide or by a change of the interface. Both are possible until v1.0:

1. **`KeyedQueue` with a queue that has only leases for single messages.** The adapter has to hold back released messages, without
   waiting in `Release`, and to lose a group as a whole. The guide should explain both, and why, as others will run into them.
2. **`Redelivery.After` for a queue with keys** delays the whole key. The guide doesn't say so.
3. **`Through` has no option for how many calls of `Receive` it makes.** The adapter can make several by itself. If that turns out to be
   difficult, an option would be better.
4. **The guide should say that queues can have messages from other programs**, and that a bad one must not end `Receive`.

## Kafka later

This needs a plan of its own. It would use a consumer group, the kind that people have today:

- **Acknowledging a position**: the adapter remembers which messages are done, and moves the position up to the first one that isn't.
  One item that takes an hour holds back the position, and after a crash, everything behind it is repeated.
- **`Release`** is up to the adapter: keep the message, and emit it again.
- **When partitions move to another process**, the first one has to finish or drop what it has in progress. `Delivery.Context` was made for
  that, and trying it is the best reason to do Kafka before v1.0.
- **Tests without Docker** may be possible with `kfake`, the fake server from the authors of `franz-go`.

## Steps

Each one ends with something that works.

0. **Try the assumptions** with throwaway code. Done, see below.
1. **The adapter** and its tests, standard and FIFO. Before that, `queuetest.RunKeyed` gets the test that is missing. Done.
2. **The service**, the store, three processes, the kill, the dashboard, the README, and links in the lists of examples in the main README and
   `examples/README.md`. Done.
3. **CI**, with the step of its own, and `run.sh`. Done, as a job of its own, so that it runs next to the other examples.
4. **The guides**: a link and the general surprises in `docs/queues.md` and `docs/shared-queue.md`, the answers to the four points
   above, and the changelog.

## Results of step 0

Tried on 2026-12-28 with ElasticMQ 1.7.1 and a rough adapter of about 300 lines, which is not kept.

| Question                                                        | Answer                                                                          |
|-----------------------------------------------------------------|---------------------------------------------------------------------------------|
| Can another process get a key that this one still works on?     | **Yes**, if the oldest message is released. Not with the others, or with new ones. |
| Does it help to hold it back?                                   | **Yes**, also for longer than a lease.                                          |
| Does the pipeline hang, with everything released or a step that fails? | No. All the messages came again within 120 ms.                           |
| A repeated ID                                                   | Dropped with success, also after the first message was deleted.                 |
| `Release` with a delay                                          | Holds up the whole key. Other keys go on.                                       |
| A repeated `ReceiveRequestAttemptId`                            | The same messages with new receipts. The first receipts are not valid anymore.  |
| `queuetest`                                                     | Passes with a standard queue in 16 seconds, with FIFO in 20, and `RunKeyed` in 5. |
| 2,000 events in three services, one stops without a word        | 5.5 seconds, 240 batches, 1,210 calls, all stored. In one process, not three yet. |
| Does the image need an account?                                 | No. It has 94 MB and starts at once. It has `wget`, which is enough for a health check. |

**`queuetest.RunKeyed` misses the mistake.** Without holding back, it found nothing in 5 of 6 runs. It releases the second message of a key, never the
oldest one while others are in progress. Others who write an adapter would not find out. So it needs a test for exactly that.

**What gets simpler:**

- **The record of a group belongs to one answer of `Receive`**, not to the adapter. While messages of a group are in progress, no others arrive, so
  a new answer always begins with new records. Nothing has to be closed.
- **`Receive` makes one call that waits up to 1 second.** If it gets 10 messages, three more calls follow at the same time, without waiting. All of that
  goes into the pipeline before the next call.

**Where ElasticMQ is more generous than SQS**, so that only the fake server can test it: it extends a lease that is over if nobody else has the
message, and it doesn't know the limit of 12 hours.

## What came out differently in step 1

- **The adapter has about 750 lines** in two files, more than twice as many as the one for PostgreSQL.
- **A call that extends leases has a fifth of the lease**, not a quarter. Then a message is still ours after two calls that hang.
- **The 12 hours are counted 5 seconds short**, as SQS refuses a time that is a moment too long, and a call takes a moment to get there.
- **A simulated SQS in memory** replaces the fake HTTP server. It works with simulated time, so the test of the 12 hours takes a second. It is stricter
  than ElasticMQ where the documentation of AWS says so.
- `run.sh` already knows which variable an example needs.

## What came out differently in step 2

- **The other processes stop when the main one is gone**, even if it was killed. Otherwise they would ask SQS for messages forever, and on AWS, that
  costs money. The queues stay in that case.
- **A process is killed after a tenth of the events is done**, so that it has something to lose.
- **`Receive` doesn't return an error while SQS is down.** It tries again, up to every 30 seconds, and writes that to the log. The first version ended
  the run, as the plan said. In a simulated outage of half an hour, that rejected healthy events: each restart gave everything in progress back,
  and with three processes, 100 deliveries were soon reached. Errors that don't pass, such as a missing permission, still end the run.
- **For the same reason, no step ends the run because something is down.** Rejected events that can't be stored go back to the queue, and events for the
  second queue wait in place.
- **The tests of the service** run three copies with simulated time: while calls fail now and then, and while the store, SQS, or only the second queue
  is down for half an hour.

## Open questions

- **Are the tests run against AWS once?** `queuetest` needs the option for the time first. Until then, the README says that the example was tested
  only with ElasticMQ.

## Decisions

- SQS comes first, and Kafka gets a plan of its own.
- The tests use ElasticMQ 1.7.1 in Docker, as 2.0.0 is a release candidate.
- v0.6.0 doesn't wait for this example.

## Sources

- [SQS quotas for messages](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/quotas-messages.html),
  [visibility timeout](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/sqs-visibility-timeout.html),
  [delivery of FIFO queues](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/FIFO-queues-understanding-logic.html),
  [deduplication](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/SQSDeveloperGuide/using-messagededuplicationid-property.html),
  [SendMessageBatch](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_SendMessageBatch.html),
  [ReceiveMessage](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_ReceiveMessage.html),
  [DeleteMessage](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_DeleteMessage.html),
  [ChangeMessageVisibility](https://docs.aws.amazon.com/AWSSimpleQueueService/latest/APIReference/API_ChangeMessageVisibility.html),
  [prices](https://aws.amazon.com/sqs/pricing/)
- [ElasticMQ](https://github.com/softwaremill/elasticmq)
- [Kafka 4.2](https://kafka.apache.org/blog/2026/02/17/apache-kafka-4.2.0-release-announcement/),
  [share groups in franz-go](https://pkg.go.dev/github.com/twmb/franz-go/pkg/kgo#Record.Ack)
