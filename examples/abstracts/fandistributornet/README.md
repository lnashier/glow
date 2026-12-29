### Fan In Fan Out Distribution Network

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

Four seeds send one item per second each. The nodes 1, 3, 5 and 7 are distributors and share their items, the others broadcast. `node-7` and
`node-8` also send each item twice. The numbers at the links show what that adds up to.
