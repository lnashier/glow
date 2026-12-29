### A Queue And A Database In PostgreSQL

A service that keeps its queues and its data in [PostgreSQL](https://www.postgresql.org), without any other server. It reads usage
events from a queue, adds the price for each account, and stores them with the totals of the account.

- **[queue.go](queue.go) is a queue in a table.** It has what a pipeline needs, `Publish` and `Receive`, and it keeps messages with
  the same key in one process, so it is a `KeyedQueue`. Copy it as a start for your own.
- **[service.go](service.go) is the pipeline.** Any process can look up a price. After that, `Through` with `PartitionBy` sends all the
  events of an account to the same process, and `BatchBy` stores them together.
- **[main.go](main.go) runs it.** It starts three processes, kills one of them, and checks the result.

Events can be delivered more than once, for example the ones of the killed process. The totals are right anyway: one statement
inserts the events that are new, and adds only these to the totals.

`PartitionBy` makes a difference here. On our machine, 9800 events were stored in about 250 batches, and in about 500 without it.

You need a database. With [Docker](https://www.docker.com), start one that is only for this example:

```shell
docker compose up -d --wait
export DATABASE_URL=postgres://postgres:glow@localhost:55432/postgres
```

If you use another one: the example deletes the schema `glow_example`, and the tests the ones that start with `glow_test_`.

```shell
go run .
```

To watch the three processes on the [dashboard](../../docs/dashboard.md), let the example publish events until you stop it:

```shell
go run . -serve 8080
```

Then open http://localhost:8080/pipeline/, and press `Ctrl+C` to stop. Each process has a page of its own, on the ports 8080 to 8082, and
the links at the top lead to the others. The dashed line is the queue in the middle of the pipeline. Kill one of the processes with the
command that was printed for it, and watch the others take over its work. In this mode, the totals are not checked at the end.

```shell
go test .
```

```shell
docker compose down
```

#### Good to know

- **Only one process at a time takes messages from a queue**, for a moment, so that two of them can't get the same key. The work
  itself is not limited by that.
- **A process looks for messages every 50 ms** when there are none. `LISTEN` and `NOTIFY` would be faster, and need more code.
- **An account with a lot of events stays with one process.** Others can't help with it, that is what keys are for.
- **A process that was cut off for longer than the lease** stops working on its messages as soon as it finds out, because others may
  have them.
- **The lease is 2 seconds** to make the example quick. Use a longer one, such as 30 seconds, so that a slow network or a busy
  machine doesn't look like a crash.
