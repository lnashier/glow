### Crawl A Website

Visits all the pages of a website, and adds them to an index. A page leads to more pages, so the network has a **cycle**: `follow` sends
new links back to the fetchers. [pipe](https://pkg.go.dev/github.com/lnashier/glow/pipe) doesn't allow that, so it is made with
[typed](https://pkg.go.dev/github.com/lnashier/glow/typed):

```
start ──> fetch-1, fetch-2, fetch-3 ──> parse ──> index
                    ^                     │
                    └────── follow <──────┘
```

[main.go](main.go) shows what a cycle needs:

- **Somebody has to end it.** The input of a cycle never ends by itself. The example counts the work that is left, and stops the network
  when there is none.
- **It needs a buffer.** Without one, all nodes of the cycle can end up waiting for each other. Here, the links back to the fetchers have
  room for every page.
- **Shared work.** `start` and `follow` are distributors, so each page goes to only one of the fetchers.

The website is made up, so nothing is needed from the internet.

```shell
go run .
```

It takes less than a second. To watch it on the [dashboard](../../docs/dashboard.md#networks), let it crawl the same website again and
again:

```shell
go run . -serve 8080
```

Then open http://localhost:8080/network/, and press `Ctrl+C` to stop.

The fetchers are the slowest nodes. Their bar is only half full, but the page says "97% busy with items from follow": a node handles one
page at a time from each link, and hardly anything comes from `start`.
