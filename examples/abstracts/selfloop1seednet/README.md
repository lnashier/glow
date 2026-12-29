### Once Single Seed One Node Self Loop Network

This configuration effectively addresses the issue of "indefinite wait" by introducing a single seed node to kickstart
the flow of information throughout the network. Additionally, another node, serving as a processor, manages incoming
data and channels it back to itself, creating a perpetual loop within the network.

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

The seed sends a single item after five seconds, and is done. `node-2` works on it for a second and sends it back to itself, again and
again. That link is the small loop at its side, and it keeps `node-2` busy all the time.
