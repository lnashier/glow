# Migrating from flow

Packages `flow` and `flow/plug` were deprecated in v0.4.0, and removed in v0.5.0. Stay on v0.4.0 until you have migrated.
v0.4.0 has `pipe` and `typed` too, so you can move one pipeline at a time.

- For pipelines, use [`pipe`](https://pkg.go.dev/github.com/lnashier/glow/pipe).
- For networks with cycles, use [`typed`](https://pkg.go.dev/github.com/lnashier/glow/typed). `pipe` doesn't support cycles, so a pipeline always ends when its input
  does.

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

Connect steps by using their streams instead of keys:

| `flow`                              | `pipe`                                   |
|-------------------------------------|------------------------------------------|
| `Connection("a")` in two steps      | use the stream of `a` twice              |
| `Connection("a", "b")`              | `pipe.Merge(a, b)`                       |
| `StepKey("a")`                      | `pipe.Key("a")`, only for names          |

## What changes

- **`Distributor` is gone.** Replicas always share the data. In `flow`, every replica processed all the data unless the
  previous step was a distributor. If you need that, use the stream more than once:

  ```go
  for range 3 {
  	stream.Capture(f)
  }
  ```

- **Different steps can't share data.** Each step gets all of it. To split data between different functions, use `typed` with
  `glow.Distributor()`.
- **`Replicas(n)` is a limit.** A step makes at most `n` calls at a time, one by default.
- **You don't need `Combine`** to process items one at a time. Use `pipe.Merge` to join streams.
- **`Collect` doesn't sort.** Call `slices.Sort` or `slices.SortFunc` on the result.
- **Every stream must be used.** End with `Capture` when there is nothing to pass on.
- **`plug` has no replacement.** Use `os.ReadFile`, `bufio.Scanner` and `strings.FieldsFunc`.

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

A cycle doesn't end on its own. Stop the network, or return `glow.ErrNodeGoingAway` from one of the nodes.
