### A Service With Queues In Amazon SQS

A service that reads usage events from a queue in [Amazon SQS](https://aws.amazon.com/sqs/), adds the price for each account, and stores them with
the totals of the account.

- **[queue.go](queue.go) and [publish.go](publish.go) are the adapter for SQS.** It works with standard queues, and with FIFO queues, which keep
  messages with the same key in one process. Copy these two files as a start for your own. The [guide](../../docs/queues.md) explains what a
  pipeline needs from a queue.
- **[service.go](service.go) is the pipeline.** Any process can look up a price. After that, `Through` with `PartitionBy` sends all the
  events of an account to the same process, through a FIFO queue.
- **[main.go](main.go) runs it.** It starts three processes, kills one of them, and checks the result.
- **[store.go](store.go) stands for a database.** It is in the main process, and ignores events that it has already.
- **[connect.go](connect.go)** decides which server is used.

You don't need an AWS account. With [Docker](https://www.docker.com), start [ElasticMQ](https://github.com/softwaremill/elasticmq), a local
server with the same API:

```shell
docker compose up -d --wait
export SQS_ENDPOINT=http://localhost:59324
```

```shell
go run .
```

It takes about 6 seconds, most of them to wait until the lease of the killed process is over. To watch the three processes on the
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

#### With the real service

`SQS_ENDPOINT=aws` uses AWS with the credentials and the region of your machine, and that costs a little. The example and its tests create queues with names
that start with `glow-example-` and `glow-test-`, and delete them in the end. If the main process is killed, the queues stay. This lists them:

```shell
aws sqs list-queues --queue-name-prefix glow-
```

**The adapter has not been tested with the real service yet**, only with ElasticMQ, and with a simulated SQS that follows the documentation of AWS.

#### Good to know

- **The order is not kept, not even with a FIFO queue.** The adapter publishes with several calls at the same time, and an item that is delivered
  again comes after later ones. The FIFO queue is there to keep keys in one process. If you need an order, put a number into the data.
- **A FIFO queue hands out up to 10 messages of a key**, and no more until these are done. A larger size for `BatchBy` would only make it wait
  until its time is up.
- **`Redeliver` holds up the whole key** in a FIFO queue: for the delay, and until the other messages of the key are done.
- **A FIFO queue drops a message with an ID that it has seen in the last 5 minutes**, and reports success, even if the first one is done. So a
  message that was set aside can't be published again right away, unless it gets another ID.
- **Every delivery counts for `MaxDeliveries`**, also with `Uncounted`. That is why it is 100 here, which is enough for an outage of about an hour. If
  the queue has a dead-letter queue, its limit counts the same way, so use only one of the two.
- **A run that ends with an error gives everything in progress back**, and that counts as a delivery, too. If it happens again and again in an outage,
  healthy events are rejected. So the adapter keeps trying to receive while SQS is down, and writes that to the log, and no step ends the run
  because something is down.
- **`Ack` can succeed although the message comes again**, if the lease has ended before. Changes have to be safe to repeat.
- **An item can be in progress for 12 hours at most**, and a message stays in the queue for 4 days unless the queue is configured otherwise.
- **A message can have about 780 KB**, as the limit is 1 MiB and the body is sent as Base64.
- **Messages from other programs** are passed on as they are, with the ID that SQS has given them.
- **What costs money:** each call, and each 64 KB of it. While a queue is empty, each process asks about once per second. Items in progress need calls
  to extend their lease, so `MaxInFlight` is low here. The lease is 5 seconds to make the example quick. Use 30 seconds or more, which is also
  safer with a slow network.
- **Permissions:** `sqs:SendMessage`, `sqs:ReceiveMessage`, `sqs:DeleteMessage` and `sqs:ChangeMessageVisibility`. The example and the tests also need
  `sqs:CreateQueue` and `sqs:DeleteQueue`.
