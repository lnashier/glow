### Once Double Seed Two Nodes Loop Network (Once Double Seeded Two Nodes Ping-Pong Network)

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

Two seeds send one item each, and are done. Both items go back and forth between the other two nodes. `node-3` takes a second for each, so there
is always one waiting for it, and it is the slowest node.
