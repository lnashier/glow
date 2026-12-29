### Single Seed Multi Nodes Broadcast Network

This configuration closely resembles the basic setup, with information flowing from the seed node through each
intermediate node until it reaches the network's end. However, in this variation, after processing, one transit node
broadcast incoming events to the subsequent nodes in the chain and other transit node distributes incoming events to the
subsequent nodes in the chain.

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

There is one item per second. `node-2` broadcasts, so `node-4` and `node-5` both get every item. `node-3` is a distributor, so `node-6` and
`node-7` share them. Compare the numbers at their links.
