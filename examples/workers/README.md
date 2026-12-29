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

Then open http://localhost:8080/pipeline/, and press `Ctrl+C` to stop. Each process has a page of its own, on the ports 8080 to 8084, and
the links at the top lead to the others. The first three transcribe, and the last two store.
