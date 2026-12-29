# Dashboard

Package `dashboard` has a web page that shows a pipeline, or [a network](#networks), while it runs: how the steps are connected, how fast they are, what fails,
and which step slows down the others.

![The dashboard of the ingest example](images/dashboard.jpg)

```go
mux.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("orders", p)))
```

Open `/pipeline/`, with a slash at the end. The page is a part of your program, so there is nothing to install, and it needs nothing
from the internet. To try it, run the [ingest example](../examples/ingest/README.md), or one of the [others](../examples/README.md).

## Read it

Each box is a step, with the items per second and a bar that tells where its time went:

| Part of the bar | Meaning                                              |
|-----------------|------------------------------------------------------|
| Busy            | Your function is running.                            |
| Waiting         | A rate limit or the delay of a retry holds it back.  |
| Blocked         | The next step isn't ready to take the item.          |
| Idle            | There is nothing to do.                              |

- **The slowest step has a thick border**, and is named at the top. It is the one that was busy or waiting most of the last 10 seconds.
  If it has replicas, that is their average. See how to [make it faster](metrics.md#find-the-slow-step).
- **A dotted red line** carries the items that a step has set aside, and **a dashed line** goes through the queue of a `Through`.
- **The first step of a pipeline** also waits for its input, and nobody can tell that apart from work. So its bar shows both as idle.
- **Point at a step** to see its numbers and its neighbours. The table at the end has the numbers of all steps.

## Networks

A network made with `glow` or `typed` doesn't measure its nodes. A `Monitor` does that, and has the page:

```go
m := dashboard.NewMonitor()
net := glow.New(m.Option())
// add nodes and links

mux.Handle("/network/", http.StripPrefix("/network", m.Handler("crawler")))
```

![The dashboard of the crawler example](images/dashboard-network.jpg)

It looks like the page of a pipeline, with these differences:

- **Each link shows its items per second.** A node with `Distributor` says "shares", and its links show how it shares the items.
- **The slowest node is the one with the busiest link.** A node handles one item at a time for each incoming link. So it can be at its
  limit although its bar is only half full. The page tells which link it is, and the bar is the average of all links.
- **An error ends the session.** The page tells which node has failed and when, but not the error, because that could contain an item.
  You get it from `Start`.
- **A node with a `StreamFunc` has a dotted line instead of a bar.** It reads the items itself, so nobody knows when it works.
- **A node says "left"** after it has returned `ErrNodeGoingAway`, and "done" when it has nothing left to do. A node without
  any link that is in use says "not used".
- **"Stuck"** means that nodes wait for each other and nothing moves anymore. That can happen in a cycle without enough buffer.
- **Networks with more than 100 nodes or 1000 links** are not drawn. The table still has all the numbers.

Use one monitor for each network. If you have other middleware, put the option of the monitor first to include the time it takes.
Measuring costs up to 0.5 µs for each item and node, on an Apple M1 Max. A network without a monitor pays nothing.

For a pipeline, use `dashboard.Handler`. A monitor would show its nodes instead of its steps.

## Before you use it in production

- **There is no access control.** Whoever can open the page sees the names and the numbers of the steps, but never the data of the
  items, and can't change anything. Serve it on an internal address, or put your own check in front of it.
- **It shows one process.** When several of them share the work, each one has a page of its own. To get from one to the next, give all
  of them the same links, such as `dashboard.Link("worker 2", "http://10.0.0.2:8080/pipeline/")` after the pipeline. To add them up, and to look back in
  time, send the values to a metrics system, see [metrics](metrics.md#export-the-values).
- **It costs next to nothing.** The page asks for new numbers once per second, and only while somebody looks at it.
- **Steps of another process are faded.** With `RunParts`, a process builds the whole pipeline and runs only some of it. The page shows all
  the steps, and says "not in this process" at the others. Switch on "Only this process" to hide them.
- **Give your steps a `Key`**, so that they have names you know.

To draw a page of your own for a pipeline, use `Stats` and `Edges` of the pipeline. `Edges` tells how the steps are connected.
