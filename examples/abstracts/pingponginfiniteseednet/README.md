### Infinite Single Seed Two Nodes Loop Network

This configuration may seem straightforward initially, but it encounters a hurdle with race conditions. As the seed node
continues to emit more events, the communication could eventually, based on link channel size, grind to a halt resulting
in a deadlock.

![](shapes/network.svg)

```shell
go run .
```

```shell
dot -Tsvg -o shapes/network.svg bin/network.gv
dot -Tsvg -o shapes/network-tally.svg bin/network-tally.gv
```

![](shapes/network-tally.svg)

#### Watch it

```shell
go run . -serve 8080
```

Then open http://localhost:8080/network/ to see the network on the [dashboard](../../../docs/dashboard.md#networks), and press `Ctrl+C` to stop.

This is what a deadlock looks like. The seed keeps sending, until every node waits for the next one. After a few seconds, all bars are green,
which means blocked, the numbers at the links are zero, and the page says "Stuck".
