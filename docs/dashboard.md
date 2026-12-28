# Dashboard

Package `dashboard` has a web page that shows a pipeline while it runs: how the steps are connected, how fast they are, what fails,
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

## Before you use it in production

- **There is no access control.** Whoever can open the page sees the names and the numbers of the steps, but never the data of the
  items, and can't change anything. Serve it on an internal address, or put your own check in front of it.
- **It shows one process.** When several of them share the work, each one has a page of its own. To add them up, and to look back in
  time, send the values to a metrics system, see [metrics](metrics.md#export-the-values).
- **It costs next to nothing.** The page asks for new numbers once per second, and only while somebody looks at it.
- **Give your steps a `Key`**, so that they have names you know.

To draw a page of your own, use `Stats` and `Edges` of the pipeline. `Edges` tells how the steps are connected.
