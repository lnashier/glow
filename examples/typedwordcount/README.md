### Typed Word Count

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

Then open http://localhost:8080/network/ to see the network on the [dashboard](../../docs/dashboard.md#networks), and press `Ctrl+C` to stop. It counts the same file
again and again, as once is over too quickly.

`lines` shares the lines between the four counters, so each one gets about a quarter of them. They have hardly anything to do.
