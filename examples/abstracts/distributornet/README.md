### Infinite Single Seed One Way Distribution Network

This configuration illustrates a simple arrangement where the seed node distributes events among its connected nodes.

![](shapes/network.svg)

```shell
go run .
```

```shell
dot -Tsvg -o shapes/network.svg bin/network.gv
dot -Tsvg -o shapes/network-tally.svg bin/network-tally.gv
dot -Tsvg -o shapes/network-modified.svg bin/network-modified.gv
dot -Tsvg -o shapes/network-modified-tally.svg bin/network-modified-tally.gv
dot -Tsvg -o shapes/network-purged.svg bin/network-purged.gv
dot -Tsvg -o shapes/network-undone.svg bin/network-undone.gv
dot -Tsvg -o shapes/network-undone-tally.svg bin/network-undone-tally.gv
```

Network after processing some data:

![](shapes/network-tally.svg) 

Network is modified to pause communication between `node1` and `node4` and link from `node1` to `node2` is removed.  

![](shapes/network-modified.svg) 

Further data processing results in no communication between `node1` and `node4`, and between `node1` and `node2`:

![](shapes/network-modified-tally.svg)

Network is purged to clean up removed links and isolated nodes:

![](shapes/network-purged.svg)

Network is modified again to put back `node2` and linked to `node1` and communication between `node1` and `node4` is resumed.

![](shapes/network-undone.svg)

Network after processing data with re-addition of `node2` linked to `node1` and communication between `node1` and `node4` being resumed:

![](shapes/network-undone-tally.svg)

#### Watch it

```shell
go run . -serve 8080
```

Then open http://localhost:8080/network/ to see the network on the [dashboard](../../../docs/dashboard.md#networks), and press `Ctrl+C` to stop.

`node1` shares its items between the others, one per second. The example goes through three phases, and you can watch the links change:

1. For 30 seconds, all three nodes get items.
2. For 60 seconds, `node3` gets everything. The link to `node4` is paused and drawn in gray, and the one to `node2` is removed, so `node2`
   stands alone.
3. After that, all of them are back, until you stop it.

`Ctrl+C` ends only the current phase, so press it once for each one that is left.
