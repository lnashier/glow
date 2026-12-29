# Plan: the dashboard for networks

Status: approved on 2026-12-28, all steps are built. Tried out with a prototype before, and reviewed with 11 findings that are all in
here.

## Question

Somebody builds a network with `glow` or `typed`, without `pipe`. How can they use the dashboard?

## Answer

**With one option and one line, and they see nearly everything that a pipeline shows, also the slowest node.**

```go
m := dashboard.NewMonitor()
net := glow.New(m.Option())
// add nodes and links

mux.Handle("/network/", http.StripPrefix("/network", m.Handler("crawler")))
```

- **A network measures only how many items pass over each link.** `Middleware` sees every call of a node function and every `emit`, so
  the monitor can measure the rest from outside. Networks without a monitor pay nothing.
- **The option finds out which network it belongs to**, so nobody can give the page a different one by mistake. A monitor is for one
  network. If its option is used for a second one, the page says so, because keys of nodes are unique only in one network.
- **The core needs one small addition**, see below.

## What the core needs

```go
// LinkOf returns the link that the item of a node function came from. Call it with the context of the function.
// There is none for a seed node, and for a node with a StreamFunc.
func LinkOf(ctx context.Context) (*Link, bool)
```

`Middleware` can't find this out today, and two things depend on it:

- **Which link is at its limit.** A node handles one item at a time for each incoming link. If one of two links is stuck, the node is
  busy only half of the time. See [measure each link](#measure-each-link).
- **Which node has a `StreamFunc`.** It has incoming links, but its call has none.

It costs nothing per item: the context is made once for each link in every session.

The number of links needs `Link.Paused`, and showing distributors needs `Node.Distributor`.

## Rules for the numbers

### Measure each link

The time of a node is measured for each incoming link on its own. The bar shows the average, and **the slowest node is the one with
the busiest link**. In the prototype, which used the average, a node had one of two links completely stuck and showed 51% busy. With
three links it would be about 33%, and the page would say that there is no slow node.

If the busiest link is far above the average, the page says so: "busy 100% with items from `orders`".

### Count each call once

A function can emit from several goroutines at the same time. A call is blocked while at least one of its emits waits, and busy
otherwise. The prototype added up the emits, and got 439% blocked. An emit after the function has returned doesn't count, as its data
may be dropped.

### Add up sessions

A network can stop and start again, and `Uptime` covers only the last session. So the monitor measures by itself from when a node starts
until it stops, and adds up all sessions. Otherwise, busy time grows while the total doesn't, and a node seems to be never idle. It has
to notice the end of a session, also if the network stops with an error.

If links are added, paused or removed between two sessions, the number of links changes. The values must never go down because of that.

### Nodes without a bar

- **A seed node** also waits for its input, and that looks like work. It gets the gray bar that the first step of a pipeline has.
- **A node with a `StreamFunc`** reads the data itself, so nobody knows when it works. It has no bar and is never the slowest. The items
  that go in come from the links.
- **A node that has left** by returning `ErrNodeGoingAway` says "left". It would look idle otherwise.

## What the page shows

| Pipeline                                  | Network                                                                                              |
|-------------------------------------------|------------------------------------------------------------------------------------------------------|
| Replicas                                  | The number of incoming links, which is how many items a node can handle at a time.                    |
| Retries, waiting, late, acks, in progress | Networks don't have these, so the page leaves out the tiles, the columns and the part of the legend. |
| Failed items                              | An error ends the session. The page shows **which node** failed and when, but **not the text** of the error. |
| Numbers of steps                          | Also the items per second of each link. They show how a distributor shares the work.                 |
| Never a cycle                             | Cycles are normal.                                                                                   |

**Why not the text of an error?** It often contains the item, such as `can't charge card 4111`. The dashboard promises never to show
data. Whoever needs the text finds it in the logs.

### Cycles

A link that closes a cycle goes back up at the side. It must go around the boxes: in the prototype, one ran behind a box, and it was
not clear where it came from. A node that is linked to itself gets a small loop. A cycle without a seed node must be drawn too.
Nodes that do the same, such as workers that share the data, stay beside each other.

### Large networks

The page draws up to 100 nodes and 1000 links. Above that, it shows only the summary and the table. The prototype needed 28 ms for 1800
links, 0.4 seconds for 7200 and 2.8 seconds for 20,000, and the browser can't do anything else meanwhile. A drawing of that size can't
be read anyway.

## What the prototype showed

| Network                                             | Result                                                                                  |
|-----------------------------------------------------|-----------------------------------------------------------------------------------------|
| Two workers of different speed share the data       | Works. The slow worker was named, 97% busy. The fast one was 75% busy and 24% blocked.  |
| A crawler with a cycle, and a node linked to itself | Works, except for the line behind a box.                                                |
| A node with a `StreamFunc`                          | Wrong: 100% busy. Solved by `LinkOf`.                                                   |
| One of two links is stuck                           | Wrong: 51% busy. Solved by measuring each link.                                         |
| Three sessions one after the other                  | Wrong: never idle. Solved by adding up sessions.                                        |
| Eight goroutines emit in one function               | Wrong: 439% blocked. Solved by counting each call once.                                 |
| A node leaves the session                           | Wrong: looks idle.                                                                      |
| Read the numbers 200 times while the network runs   | Works, checked with the race detector.                                                  |

**Cost** on an Apple M1 Max, with nodes that do nothing: 1.6 µs per item instead of 0.9 µs with three nodes in a row, and 0.9 µs instead of
0.5 µs with eight nodes that send to one. That doesn't matter if a node does real work. We expected that measuring each link on its own
would make the second case cheaper, but it didn't: the final version costs 0.3 µs for each item with one link, and 0.5 µs with eight.

## Steps

| # | What                                                                       | Size   | Done when                                                                                          |
|---|----------------------------------------------------------------------------|--------|----------------------------------------------------------------------------------------------------|
| 1 | Move the package from `pipe/dashboard` to `dashboard`                       | Small  | The seven examples and the guide use the new place.                                                |
| 2 | `glow.LinkOf`                                                              | Small  | It is right for all kinds of nodes, and passing data takes no longer than before.                  |
| 3 | `Monitor`, with all the rules for the numbers                              | Large  | Every row that was wrong above has a test, with simulated time.                                    |
| 4 | Tests for the layout of the page, in CI                                    | Small  | No box covers another one, and no line crosses a box, for a set of pipelines and networks.          |
| 5 | The page for networks: cycles, links, large networks, and what is left out | Medium | The tests of step 4 pass with cycles. Checked in the browser with the networks of the prototype.    |
| 6 | An example with a cycle that runs until it is stopped, and a part in the guide | Small | `examples/run.sh` runs it, and the guide says what is different from a pipeline.                |
| 7 | Paused links in gray, and distributors in another way                      | Small  | Built with step 3, because the number of links needs it.                                           |

- **Step 1 should happen before v0.6.0 in any case.** Nobody uses the package yet, so moving it is free now.
- **Step 4 comes before the page changes**, because the layout has no tests today. They also protect the page of pipelines. They run with
  Node.js, which the machines of GitHub have, and add nothing to the module.
- Steps 2 to 6 belong together. Nothing of them is useful alone.

## What we would not do

- **Measure in the core all the time**, as `pipe` does. It would slow down every network, and `Middleware` is enough.
- **Attach the page to a network that has no monitor**, with only the drawing and the traffic. It would be a second kind of page
  that shows less, to save one option.
- **Use a monitor for a pipeline.** It would show the nodes instead of the steps. `dashboard.Handler` shows more.

## Good to know

- **The monitor measures what is inside of it.** With other middleware, put it first to include the time of the others.
- **A program that uses only `glow` compiles `pipe` too**, because both pages are in one package. That adds no other dependency.
- **There is still no access control**, as for pipelines.

## Open questions

| Question                         | Suggestion                                                                                                    |
|----------------------------------|---------------------------------------------------------------------------------------------------------------|
| Move the package to `dashboard`? | Yes, now.                                                                                                     |
| Is `LinkOf` a good name?         | It fits to `DeliveryOf` and `HeadersOf` in `pipe`, which also take the context of a function.                  |
| Do we need it?                   | Nobody has asked yet. With the review, it is more work than the dashboard for pipelines was. Step 1 is cheap. |
