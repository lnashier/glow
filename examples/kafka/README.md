### A Queue In Kafka

An adapter for [Apache Kafka](https://kafka.apache.org), to copy into your own project. It reads a topic with a consumer group, and acknowledges each
message by itself, although Kafka knows only one position for each partition. The [guide](../../docs/queues.md) explains what a pipeline needs from a
queue.

- **[queue.go](queue.go)** publishes and delivers messages.
- **[member.go](member.go)** is the process as a member of the group: it joins, gives partitions back, and notices when it is cut off.
- **[state.go](state.go)** knows which messages are done, and puts that into a note that Kafka stores together with the position.
- **[connect.go](connect.go)** creates and deletes topics for the tests.

It uses the client [franz-go](https://github.com/twmb/franz-go), which is written in Go.

```shell
go test .
```

The tests start a fake server in memory. To run them with a real one, start it with [Docker](https://www.docker.com):

```shell
docker compose up -d --wait
KAFKA_BROKERS=localhost:59092 go test .
docker compose down
```

They create topics with names that start with `glow-test-`, and delete them in the end.

**Not tested yet:** several brokers, encryption and sign-in, and hosted Kafka.
