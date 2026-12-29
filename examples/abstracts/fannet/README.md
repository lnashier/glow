### Fan In Fan Out Broadcast Network

This represents a fan-in fan-out broadcast network configuration. Here, a summarization node gathers all events in one
location and then disperses them, broadcasting incoming events to subsequent nodes in the chain.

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

Three seeds send one item every five seconds each. `node-5` gathers all of them, and sends each one to all three nodes after it.
