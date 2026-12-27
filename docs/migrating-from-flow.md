# Migrating from flow

Package `flow` is deprecated. It keeps working and gets bug fixes, and will be removed in v1.0.

- For pipelines, use [`pipe`](../pipe).
- For networks with cycles, use [`typed`](../typed). `pipe` doesn't support them, so that a pipeline always ends when its
  input ends.

## Sequential

```go
// flow
err := flow.Sequential().
	Read(func(ctx context.Context, emit func(any)) error { ... }, flow.Distributor()).
	Filter(func(in any) bool { return in.(int)%2 == 0 }, flow.Replicas(4)).
	Count(func(num int) { fmt.Println(num) }).
	Run(ctx).
	Error()

// pipe
p := pipe.New()
count := pipe.Read(p, func(ctx context.Context, emit pipe.Emit[int]) error { ... }).
	Filter(func(n int) bool { return n%2 == 0 }, pipe.Replicas(4)).
	Count()
if err := p.Run(ctx); err != nil {
	return err
}
fmt.Println(count.Value())
```

## Plan

Steps are connected by using their streams, instead of keys:

| `flow`                              | `pipe`                                   |
|-------------------------------------|------------------------------------------|
| `Connection("a")` in two steps      | use the Stream of `a` twice              |
| `Connection("a", "b")`              | `pipe.Merge(a, b)`                       |
| `StepKey("a")`                      | `pipe.Key("a")`, only for names          |

## What is different

- **`Distributor` is gone.** Replicas always share the data. Without `flow.Distributor()` on the previous step, every
  replica processed all the data. If that is what you need, use the Stream more than once:

  ```go
  for range 3 {
  	stream.Capture(f)
  }
  ```

- **Sharing data between different steps** is not supported by `pipe`, each of them gets all the data. Use `typed` with
  `glow.Distributor()`.
- **`Replicas(n)` is a limit.** The function of a step is called at most `n` at a time, one by default.
- **`Combine` is not needed** to process data one at a time. Use `pipe.Merge` to join streams.
- **`Collect` doesn't sort.** Use `slices.Sort` or `slices.SortFunc` on the result.
- **Every Stream has to be used.** End with `Capture` when there is nothing to pass on.
- **`plug`:** use `os.ReadFile`, `bufio.Scanner` and `strings.FieldsFunc`.

## Cycles

```go
net := glow.New()

start, err := typed.AddSource(net, "start", func(_ context.Context, emit typed.Emit[int]) error {
	emit(1)
	return nil
})
// handle err
ping, err := typed.AddFunc(net, "ping", func(_ context.Context, n int) (int, error) {
	if n > 10 {
		return 0, glow.ErrNodeGoingAway // ends the loop
	}
	return n + 1, nil
})
// handle err
pong, err := typed.AddFunc(net, "pong", func(_ context.Context, n int) (int, error) { return n, nil })
// handle err

err = typed.Connect(net, start, ping)
// handle err
err = typed.Connect(net, ping, pong)
// handle err
err = typed.Connect(net, pong, ping)
// handle err

err = net.Start(ctx)
```

A loop doesn't end on its own. Stop the Network, or return `glow.ErrNodeGoingAway` from one of the Nodes.
