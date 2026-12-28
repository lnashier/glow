### Several Processes On Shared Queues

Transcribes recordings with two programs that share two queues. [workers.go](workers.go) has both of them:

- `transcribe` reads recordings from the first queue, and publishes transcripts to the second one. It is slow, so three copies
  run at the same time.
- `store` reads transcripts from the second queue, and stores them. Two copies run.

[main.go](main.go) starts all five processes on one machine, kills one of them while it is working, and checks that every
transcript is stored. A small server stands for a hosted queue, so there is nothing to install.

The [guide](../../docs/shared-queue.md) explains what to watch out for.

```shell
go run .
```

To watch the five processes on the [dashboard](../../docs/dashboard.md), let the example publish recordings until you stop it:

```shell
go run . -serve 8080
```

Each process has a page of its own. The three that transcribe are on http://localhost:8080/pipeline/ and the next two ports, and the two
that store on 8083 and 8084.
