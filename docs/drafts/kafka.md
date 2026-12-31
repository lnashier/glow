# Plan: an example with Kafka

Status: written on 2026-12-28, approved on 2026-12-30. All steps are done. Unlike the plan for [Amazon SQS](hosted-queue.md), this one was
written after trying it: a rough adapter of about 650 lines ran against Kafka 4.4.0 and against a fake server. It is not kept. What was not tried is
[listed below](#not-tried).

## Summary

**Build `examples/kafka`: the same service as in `examples/sqs`, with an adapter for Kafka that others can copy.**

- **The contract fits.** The interface needs no change. All tests of `queuetest.Run` pass with Kafka, and unlike
  SQS, it can also support `Uncounted`.
- **`queuetest` needs two small changes**, because it assumes things that aren't true for partitions.
- **Glow gets no dependency.** The Kafka client is only in the `go.mod` of the example, as with PostgreSQL and SQS.

## Which client

| Library                          | Written in   | Fits | Why                                                                                     |
|----------------------------------|--------------|------|-----------------------------------------------------------------------------------------|
| `twmb/franz-go`                  | Go           | Yes  | Tells when partitions come and go, can store a note with each commit, shows heartbeats, and has a fake server for tests. |
| `IBM/sarama`                     | Go           | Perhaps | The most used one. It has notes with commits too. Its mock broker needs a script for each test. |
| `segmentio/kafka-go`             | Go           | No   | Simple to use, but its reader hides when partitions move, and commits have no notes.    |
| `confluentinc/confluent-kafka-go` | C, with a Go wrapper | No | Needs a C library, which makes building the example harder.                         |

The example uses `franz-go`. All four are maintained, and it has the fewest open issues. The adapter is the only file that knows the client.

## How Kafka differs from other queues

Kafka has no leases and doesn't delete messages. A topic is split into partitions, each partition belongs to one process of a consumer group at a time, and
Kafka stores one number for it: the position up to which everything is done.

| What the contract needs    | How the adapter does it                                                                     | Tried |
|----------------------------|---------------------------------------------------------------------------------------------|-------|
| Acknowledge one message    | The position moves up to the first message that isn't done. The ones done after it are in a note, see below. | Yes |
| Keep it while in progress  | Nothing to do while the process belongs to the group.                                       | Yes   |
| Give it back, now or later | The adapter keeps the message and delivers it again. Kafka doesn't know about it.           | Yes   |
| Count deliveries           | In the note. `Uncounted` works.                                                             | Yes   |
| Keep keys in one process   | A key is always in the same partition.                                                      | Yes   |
| Tell that it was lost      | When the partition is taken away, or the process can't reach Kafka for too long.            | Yes   |

## The note

**This is the main idea.** Kafka stores up to 4 KB of text with each position. The adapter uses it for the messages after the position that are not done, and how
often each of them was delivered. Without it, a crash would repeat everything after the first message that isn't done, and an item that crashes the process
would do so forever, as nobody counts.

What it brings, measured with 20,000 messages:

| What happened                                                         | Result                                                              |
|-----------------------------------------------------------------------|---------------------------------------------------------------------|
| One message never ends, 9,000 later ones are done, then a kill        | None of the 9,000 was done again                                    |
| A process is killed in the middle of the work                         | 8 to 52 messages were done again                                    |
| A message crashes every process that gets it, with `MaxDeliveries(3)` | Set aside with the fourth delivery                                  |
| 4,500 messages open in random order, more than a note can hold        | Some were done again, none was lost                                 |

- **It is stored before messages go into the pipeline**, so that a crash counts. That is one call for each group of messages that arrives.
- **1,000 open messages fit into it**, and a partition is paused before there are many more, see below. If it gets too long anyway, the later messages are left out.
  They come again after a crash.
- **`Ack` doesn't wait until it is stored**, or a message that never ends would hold up the acks of all later ones. It is stored at most every 50 ms, and with the last
  `Ack` or `Release` of a run. If that fails, it is tried again and written to the log, but it isn't in `AckFailed`.
- **Messages in progress during a crash count too**, also healthy ones. In the test with the message that crashes, up to 140 healthy ones were set aside with it, as they
  were in progress each time. The same is true for every queue, so what is set aside has to be stored. A lower `MaxInFlight` helps.
- Other tools can reset the position. Then the note is gone, and everything from there on is delivered.

## The adapter

```go
// NewQueue doesn't connect. Processes with the same group share the messages of the topic.
func NewQueue(brokers []string, topic, group string, opt Options) (*Queue, error)
// Close ends the connection for publishing. Call it after Run has returned.
func (q *Queue) Close()
```

`Options` has the session time. Its default is 10 seconds and not the 45 of Kafka, because nobody gets the messages of a crashed process before it is over. **A heartbeat is
sent every tenth of it.** The client's default is every 3 seconds, whatever the session is. With a session of 6 seconds, a single late one would look like a lost
connection.

### Publish

- **A message is a normal Kafka record**, with the key, the body and the headers in their usual places, so other programs can read it. The ID is in the header
  `glow-id`. Records of other programs have none, and get the topic, the partition and the offset as their ID.
- **The answer for each record** goes into `NewPublishError`. One that is too large gets `pipe.Permanent`, and the others are stored.
- **The client repeats failed calls by itself**, for up to 20 seconds. During a freeze of 15 seconds, `Publish` waited and then succeeded.
- **Without a key, the ID decides about the partition.** The client would send such messages to the same partition for a long time, and one process would get all the
  work. That came up with the new test of `queuetest`.

### Receive

- **All calls of `Receive` share one member of the group.** With one for each call, a second call waited forever, because the first one still held the partition.
- **The process joins with the first call, and leaves when nobody receives and nothing is in progress.** So it leaves with the last `Ack` or `Release`,
  after a last commit. Then others take over at once. A process that doesn't use the queue never joins, as with `RunParts`.
- **One goroutine owns the state** of the partitions, and hands out the messages. The rough adapter shared it between goroutines with a lock, and two of the
  [mistakes that were hard to find](#mistakes-to-avoid) came from that.
- **`Release` only makes a note** and returns. The message is delivered again after `After`, and others go on meanwhile.
- **A partition is paused** when 1,000 of its messages are open, or when the position is 5,000 messages behind the newest one that was handed out. The second one is for
  a message that never ends. The first one is for an outage in which everything is given back with a delay: these messages don't count for `MaxInFlight`, so 6,000 of them
  waited in memory without that limit, and 1,500 with it.
- **The client may fetch 10 MB at a time** and not 50, its default for each broker, and hands over up to 500 messages.
- **A topic that doesn't exist, or a missing permission, ends `Receive` with an error.** The client hides a missing topic unless it is told not to, with
  `KeepRetryableFetchErrors`, so the rough adapter waited in silence.
  When Kafka can't be reached, it goes on to try, and writes that to the log, as the SQS adapter does.

### When partitions move

- **When another process joins or leaves**, Kafka asks this one to give up some partitions. It hands out nothing more from them, and gives the messages in
  progress 5 seconds to finish. Then their `Context` ends. When all of them are settled, it commits and lets go. The other partitions go on meanwhile.
  A function that ignores its context holds that up. It is not lost, even if it takes longer than the session, as heartbeats go on.
- **A delay of `Release` isn't kept** when the partition moves. The next process delivers the message at once.
- **When this process is cut off**, Kafka gives its partitions to others after the session time, and can't tell it. The client noticed only when the connection was
  back, 14 seconds later in a test, and until then, both processes worked on the same keys. So **the adapter keeps the time of the last heartbeat that was
  answered**, and ends the `Context` of all messages after three quarters of the session time. In the same test, no key was in two processes then,
  and nothing was done twice.
- **The clock has to allow for joining.** After a change, all processes join the group again, and the call for that returns only when the slowest one has given up its
  partitions. No heartbeats are sent meanwhile. Without an exception, the clock ended the messages of a process that had nothing to do with the change. So
  while that call is under way, the limit is 30 seconds longer, the most that Kafka waits.
- **If the connection comes back before the session is over**, the partitions are still ours, and the messages are delivered again.

| Cut off for 12 seconds, session of 4       | Same key in two processes | Done twice |
|--------------------------------------------|---------------------------|------------|
| Only the client                            | 216 times                 | 16         |
| Own clock, at the end of the session       | 16 times                  | 0          |
| Own clock, at three quarters               | Never                     | 0          |

## What the README has to say

1. **There can't be more busy processes than partitions.** Others have nothing to do. So create enough partitions.
2. **Adding partitions moves keys.** 6 of 20 keys moved when 2 partitions became 4. For a while, old messages of a key are in one partition and new
   ones in another, so two processes can have the key.
3. **After a crash, nobody gets the messages before the session is over**, 10 seconds here. A shorter time makes a slow network look like a crash.
4. **A slow message holds back its position, but not the others.** Tools show that as a growing lag.
5. **Kafka deletes messages by age, not when they are done**, after 7 days by default. Positions of a group that is not running are also deleted after 7 days, and
   then everything starts from the oldest message.
6. **Glow doesn't keep the order** of a partition, as items are processed at the same time and can come again.
7. **`BatchBy` works well**: a process gets as many messages of a key as there are.
8. **Tools that commit positions for the same group** erase the notes.
9. **A message can have about 1 MB**, unless the topic allows more.
10. **Each queue needs a group of its own.** If two topics have the same group, each change in one of them also stops the processes of the other.

## The example

The service, the store and `main.go` are the ones of `examples/sqs`, with these differences:

- **Two topics with 6 partitions**, for three processes. They are created at the start with a random name, and deleted in the end, also after `Ctrl+C`: first the
  processes stop, then the store, then the topics go.
- **`KAFKA_BROKERS` is needed.** Without it, nothing is called, so nobody gets topics in a real cluster by accident.
- **10,000 events and batches of 100**, as with PostgreSQL. `MaxDeliveries` is 20, as `Uncounted` works, and `MaxInFlight` is 200.
- **The session is 6 seconds**, so that the killed process is replaced soon.

Files: `queue.go` (the adapter), `state.go` (the state of a partition and the note, without Kafka), `queue_test.go`, `state_test.go`, `service.go`, `store.go`, `main.go`,
`compose.yaml` with `apache/kafka:4.4.0`, `README.md`, `go.mod`.

## Tests

- **`state.go` without Kafka**: random orders of delivery, `Ack`, `Release` and restarts, compared with a simple model. The note is read back each time, also when it is
  too long or damaged.
- **`queuetest` with the fake server**, `kfake`. It runs in the test process, so these need no Docker. The rough adapter passed more than 80 rounds of it. The
  fake server uses real connections, so there is no simulated time, and very many rounds use up the ports of the machine.
- **`queuetest` with a real Kafka**, 20 rounds passed in a row.
- **Processes that come and go, are killed, or are cut off**, with real processes. No key may be in two of them.
- **A process that is slow to give up a partition**, while another one that isn't concerned goes on. Nothing of that one may be cut.
- **Everything is given back with a delay**, a topic that is missing, and a session with only a few heartbeats lost.
- **An outage** that is longer than the session: 15 seconds of a frozen Kafka cost 900 repeated messages of 30,000, and none was lost.
- Planted mistakes, as before.
- **CI** gets a job of its own with Kafka, and runs the example to its end.

## Mistakes to avoid

The first three happened with the rough adapter, the last one with the real one. Each of them has a test:

1. **A commit that is given up halfway.** The last commit has to wait for the one before, and must not cancel it. Otherwise, the last acks are lost.
2. **Forgetting the old note.** After a restart, the first commit must contain what the note said about messages that didn't arrive yet. Otherwise, messages that were
   done come again.
3. **A message that is in two places.** It was handed out, and still in the list of waiting ones. Its ack was undone when the process left.
4. **A partition that is paused forever.** A process stopped when one message was holding back 5,000 others. The next one read that from the note, and sometimes paused the
   partition before the message had come again. So a partition is paused only because of messages that are already here. This showed up once in 12 runs of all tests
   under load.

## Changes to `queuetest`

Both are done, and came out differently than planned:

1. **`NoKey`** expected that a second process gets a message without a key while the first one has another in progress and doesn't receive anymore. With partitions, the
   first one may own it, and one message in progress even holds up the other partitions that are to move with it. Letting both processes receive would have hidden queues
   that treat the empty key like any other. So the test also publishes messages with keys. If the second process gets only these, that is a mistake. If it gets none at
   all, the first one owns them, which is fine.
2. **`ProcessesComeAndGo`** passed, but no key ever moved, because joining a group took longer than all of the work. So it tested nothing. Now the work takes several
   lives of a process, the lives get longer if nobody gets a message, and the test fails if no key has moved. It passes with a queue that takes 3 seconds to join.

The tests also wait longer for the first message of a process.

## What came out differently in step 2

- **The adapter has almost 1,000 lines** in three files. The member of the group has a file of its own.
- **A partition is paused at 900 open messages, and a call returns up to 250.** Up to two more calls can be on their way when it is paused, and all of that has to fit into the
  note.
- **A lock guards the state**, and not a goroutine of its own. The state of a message is in one place only, and each change is one call, so the mistakes with messages in two
  places can't happen. A model checks 300 random histories of a partition, with crashes.
- **The tests with real processes also run with the fake server**, so nobody needs Docker for them.
- With 4 kills, 150 to 330 of 12,000 messages were done again.

## What came out differently in step 3

- **10,000 events take 7 to 11 seconds**, most of that for the session of the killed process. They are stored in about 250 batches, as with PostgreSQL, and not in about 1,500
  as with Amazon SQS, where a batch has at most 10 events.
- **Like in the example with Amazon SQS, no step ends the run because something is down.** Events that can't be stored or rejected go back, and events for the second queue
  wait in place.
- **The client of the store keeps its connections.** By default, only two are kept, and 3,000 events needed 1,300 new ones. With several tests at the same time, the
  machine ran out of ports. The example with Amazon SQS had the same mistake.

## Not tried

- **Several brokers**, and a partition that moves to another one while messages are in progress.
- **Encryption and sign-in**, and hosted Kafka such as Amazon MSK or Confluent Cloud.
- **The new group protocol of Kafka 4.** The adapter uses the classic one, which all versions have. The new one has no joining, so the exception for the
  clock would not be needed.
- **Topics that keep only the newest message of a key**, and transactions. Both leave gaps between offsets. The adapter never counts offsets, so that should work.

The README names the first three as not tested.

## Steps

1. **`queuetest`**: the two changes, tested with all queues of the project. Done.
2. **The adapter** with its tests, first `state.go`. Done.
3. **The service**, with three processes, the kill, the dashboard and the README, and links in both lists of examples. Done.
4. **CI**, the guides and the changelog. The [queue guide](../queues.md#queues-that-store-a-position) has a part about positions, with the note, the shared member, the
   own clock and the four mistakes. Done.

## Decisions

- Only consumer groups, no share groups. The client accepts messages of a share group that aren't done when it asks for more, so a crash would lose them.
- Three quarters of the session for the own clock, 5 seconds to finish when a partition moves, 5,000 messages until a pause.
- v0.6.0 doesn't wait for this example.
