### Once Single Seed Multi Nodes Loop Network (Once Seeded Multi Nodes Ping-Pong Network)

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

The seed sends a single item, and is done. The item goes around the loop forever. Each of the three nodes works on it for a second, so each
one is busy a third of the time.
