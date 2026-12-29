### Infinite Single Seed One Way Linear Network

This configuration represents a basic setup where information flows from the seed node, passing through each
intermediate node until it reaches the end of the network. At each node, incoming events are processed according to its
implemented function before being forwarded to the next node in the chain.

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

Every node takes a second for each item, so all of them are busy all the time. One of the two nodes after the seed is named as the slowest.
