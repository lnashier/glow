### Word Count With Typed Pipeline

![](shapes/network.svg)

```shell
go run .
```

It is done before you can look at it. To watch it on the [dashboard](../../docs/dashboard.md), let it count the same file again and again:

```shell
go run . -serve 8080
```

Then open http://localhost:8080/pipeline/, and press `Ctrl+C` to stop.

```shell
dot -Tsvg -o shapes/network.svg bin/network.gv
dot -Tsvg -o shapes/network-tally.svg bin/network-tally.gv
```

![](shapes/network-tally.svg)
