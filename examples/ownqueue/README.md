### Bring Your Own Queue

Uses a queue that Glow doesn't know. `Adapter` in [adapter.go](adapter.go) has the two methods that a pipeline needs, `Publish`
and `Receive`, and [adapter_test.go](adapter_test.go) checks it with the tests that come with Glow. The service is simulated, so
there is nothing to install. It works like most hosted queues: a message is hidden for a while after it was delivered, and
delivered again unless it is deleted by then. The adapter also tells which messages the service has refused, and stops the work on a
message when the service has given it to somebody else.

The [guide](../../docs/queues.md) explains each part.

```shell
go run .
```

It takes less than a second. To watch it on the [dashboard](../../docs/dashboard.md), let it publish orders until you stop it:

```shell
go run . -serve 8080
```

Then open http://localhost:8080/pipeline/, and press `Ctrl+C` to stop.

One of five calls of `store` fails on purpose, so the failed count keeps growing. `unstored` gives these orders back to the queue.

```shell
go test .
```
