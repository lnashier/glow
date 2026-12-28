### Enrich Orders

Reads orders from a file, adds customer details from an API, and writes them to another file. It shows how
[pipe](https://pkg.go.dev/github.com/lnashier/glow/pipe) handles an unreliable API:

- The API is called for 8 orders at a time, and no more than 20 times in 50ms.
- The API is unreliable and limits the number of requests, so calls are retried with a growing delay.
- Lines that can't be parsed, unknown customers and orders that failed too many times go to a separate file with the reason.
- Orders are written in batches of 10, without waiting for longer than 100ms.
- `Ctrl+C` lets orders in progress finish.
- Data, retries and the time spent in every step are logged at the end, see [metrics](../../docs/metrics.md).

The API is a local server, started by the example.

![](shapes/network.svg)

```shell
go run .
cat bin/enriched.jsonl
cat bin/rejected.jsonl
```

It takes less than a second. To watch it on the [dashboard](../../docs/dashboard.md), let it process the same orders again and again:

```shell
go run . -serve 8080
```

Then open http://localhost:8080/pipeline/, and press `Ctrl+C` to stop.

`enrich` is the slowest step. It spends most of its time waiting for the rate limit and for retries, not for the API.

```shell
dot -Tsvg -o shapes/network.svg bin/network.gv
dot -Tsvg -o shapes/network-tally.svg bin/network-tally.gv
```

![](shapes/network-tally.svg)
