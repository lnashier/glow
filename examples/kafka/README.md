### A Service With Queues In Kafka

A service that reads usage events from a queue in [Apache Kafka](https://kafka.apache.org), adds the price for each account, and stores them with the
totals of the account.

- **[queue.go](queue.go), [member.go](member.go) and [state.go](state.go) are the adapter for Kafka.** It reads a topic with a consumer group, and
  acknowledges each message by itself, although Kafka knows only one position for each partition. Copy these three files as a start for your
  own. The [guide](../../docs/queues.md) explains what a pipeline needs from a queue.
- **[service.go](service.go) is the pipeline.** Any process can look up a price. After that, `Through` with `PartitionBy` sends all the
  events of an account to the same process, so that `BatchBy` can store them together.
- **[main.go](main.go) runs it.** It starts three processes, kills one of them, and checks the result.
- **[store.go](store.go) stands for a database.** It is in the main process, and ignores events that it has already.
- **[connect.go](connect.go)** creates and deletes topics.

It uses the client [franz-go](https://github.com/twmb/franz-go), which is written in Go. With [Docker](https://www.docker.com), start a broker that is only for
this example:

```shell
docker compose up -d --wait
export KAFKA_BROKERS=localhost:59092
```

```shell
go run .
```

It takes about 10 seconds, most of them to wait until the session of the killed process is over. To watch the three processes on the
[dashboard](../../docs/dashboard.md), let the example publish events until you stop it:

```shell
go run . -serve 8080
```

Then open http://localhost:8080/pipeline/, and press `Ctrl+C` to stop. Each process has a page of its own, on the ports 8080 to 8082, and the
links at the top lead to the others. Kill one of the processes with the command that was printed for it, and watch the others take over its
work. In this mode, the totals are not checked at the end.

```shell
go test .
```

```shell
docker compose down
```

Without `KAFKA_BROKERS`, the tests use a fake server in memory. The example and the tests create topics with names that start with `glow-example-` and
`glow-test-`, and delete them in the end. If the main process is killed, its topics stay.

**Not tested yet:** several brokers, encryption and sign-in, and hosted Kafka. `NewQueue` takes options of the client to sign in.

#### How messages are acknowledged

Kafka stores one position for each partition, and everything before it is done. But messages are done in any order. So the adapter moves the position to the
first message that is not done, and stores a note with it: which of the later ones are not done either, and how often they were delivered. After
a crash, the next process reads the note. So only what was done in the last moment is done again, and a message that crashes the process is
counted.

#### Good to know

- **More processes than partitions have nothing to do.** So create enough partitions at the start.
- **Adding partitions later moves keys.** For a while, old messages of a key are in one partition and new ones in another, and two processes can have the
  key.
- **After a crash, nobody gets the messages before the session is over.** It is 6 seconds here, and 10 by default. With a shorter one, a slow network looks like a
  crash.
- **When a process joins, others give partitions to it.** Messages in progress have 5 seconds to finish. Then the context of their functions is done.
  Functions that don't look at it hold up all the processes.
- **A process that can't reach Kafka stops working on its messages** before the session is over, as others get them then.
- **A slow message holds back the position, but not the other messages.** Tools show that as a growing lag. After 5,000 of them, its partition waits.
- **Kafka deletes messages by age, not when they are done**, after 7 days by default. If a group is not running for 7 days, its positions are deleted too, and it
  begins with the oldest message.
- **The order is not kept**, as items are processed at the same time, and can come again. If you need an order, put a number into the data.
- **When a message crashes the process, others that are in progress are counted with it**, and can be set aside too. A low `MaxInFlight` keeps that small.
- **Give each topic a group of its own**, and don't let other tools change its positions. That deletes the note.
- **A message can have about 1 MB**, unless the topic and the client are configured for more.
