### Bring Your Own Queue

Uses a queue that Glow doesn't know. `Adapter` in [adapter.go](adapter.go) has the two methods that a pipeline needs, `Publish`
and `Receive`, and [adapter_test.go](adapter_test.go) checks it with the tests that come with Glow. The service is simulated, so
there is nothing to install. It works like most hosted queues: a message is hidden for a while after it was delivered, and
delivered again unless it is deleted by then.

The [guide](../../docs/queues.md) explains each part.

```shell
go run .
```

```shell
go test .
```
