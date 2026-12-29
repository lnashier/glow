### One Pipeline In Several Processes

[pipeline.go](pipeline.go) has a pipeline that `Through` cuts into two parts, `resize` and `store`. Every process builds the whole
pipeline. Then it runs all of it with `Run`, or some parts with `RunParts`.

[main.go](main.go) does both. First, one process runs everything. Then two processes run the first part and two others the second
one. The result has to be the same. The processes that store share a rate limit, see `RateLimiter`.

A small server stands for a hosted queue and the shared limit, so there is nothing to install. The
[guide](../../docs/shared-queue.md) explains what to watch out for.

```shell
go run .
```

To watch the four processes on the [dashboard](../../docs/dashboard.md), let the example publish photos until you stop it:

```shell
go run . -serve 8080
```

Then open http://localhost:8080/pipeline/, and press `Ctrl+C` to stop. Each process has a page of its own, on the ports 8080 to 8083, and
the links at the top lead to the others. All of them show the whole pipeline. The steps that run in the other processes are faded, and the switch
"Only this process" hides them.
