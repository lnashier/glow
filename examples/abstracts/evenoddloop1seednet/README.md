### Seeded Multi Nodes Even-Odd Loop Network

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

The seed sends 1 and 2. `node-1` lets only the odd number through and `node-2` only the even one, so each loop has a single number that goes
around forever. Each node works for a second, so it is busy a third of the time. The first three nodes are done early.
