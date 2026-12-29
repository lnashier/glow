### Once Single Seed Two Nodes Loop Network (Once Seeded Two Nodes Ping-Pong Network)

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

The seed sends a single item, and is done. The item goes back and forth between the other two. `node-1` works on it for a second, and `node-2`
sends it right back. `node-1` is the slowest node although its bar is only half full: it has two links, and only the one from `node-2` has
something to do.
