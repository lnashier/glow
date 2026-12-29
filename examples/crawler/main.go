// Crawler visits all the pages of a website. A page leads to more pages, so its network has a cycle, and that is why it isn't a
// pipeline.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/typed"
)

func main() {
	serve := flag.Int("serve", 0, "crawl the website again and again, and show the network on this port")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *serve); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, serve int) error {
	opt := []glow.NetworkOpt{glow.StopOnDone()}
	if serve > 0 {
		monitor := dashboard.NewMonitor()
		opt = append(opt, monitor.Option())
		show(serve, monitor)
	}
	net := glow.New(opt...)
	c := &crawl{seen: make(map[string]bool), again: serve > 0, finished: make(chan struct{}, 1)}
	if err := c.build(net); err != nil {
		return err
	}
	if serve == 0 {
		// A cycle doesn't end by itself, so somebody has to notice that there is nothing left to do
		go func() {
			<-c.finished
			_ = net.Stop()
		}()
	}
	if err := net.Start(ctx); err != nil {
		return err
	}
	fmt.Printf("%d pages in the index, %d links were seen before\n", c.indexed.Load(), c.repeated.Load())
	return nil
}

// crawl is one visit of the website, or many of them if again is set.
type crawl struct {
	again    bool
	finished chan struct{} // gets a value when all pages are done

	mu   sync.Mutex
	seen map[string]bool

	open              atomic.Int64 // work that is left, two for each page: follow its links, and add it to the index
	indexed, repeated atomic.Int64
}

// build makes this network. The three fetchers share the pages:
//
//	start ──> fetch-1, fetch-2, fetch-3 ──> parse ──> index
//	                    ^                     │
//	                    └────── follow <──────┘
func (c *crawl) build(net *glow.Network) error {
	start, err := typed.AddSource(net, "start", c.start, glow.Distributor())
	parse, e := typed.AddNode(net, "parse", c.parse)
	err = errors.Join(err, e)
	follow, e := typed.AddNode(net, "follow", c.follow, glow.Distributor())
	err = errors.Join(err, e)
	index, e := typed.AddSink(net, "index", c.index)
	err = errors.Join(err, e)
	if err != nil {
		return err
	}
	for i := range 3 {
		fetch, err := typed.AddFunc(net, fmt.Sprintf("fetch-%d", i+1), fetch)
		if err != nil {
			return err
		}
		// Without a buffer, a cycle can get stuck: follow waits for a fetcher, the fetchers wait for parse, and parse waits for
		// follow. This one has room for all the pages.
		err = errors.Join(typed.Connect(net, start, fetch), typed.Connect(net, follow, fetch, glow.Size(pages)), typed.Connect(net, fetch, parse))
		if err != nil {
			return err
		}
	}
	return errors.Join(typed.Connect(net, parse, follow), typed.Connect(net, parse, index))
}

// start sends the first page. If the crawl is repeated, it does that again when all pages are done.
func (c *crawl) start(ctx context.Context, emit typed.Emit[string]) error {
	for {
		c.mu.Lock()
		clear(c.seen)
		c.seen["/"] = true
		c.mu.Unlock()
		c.open.Add(2)
		if !emit("/") || !c.again {
			return nil
		}
		select {
		case <-c.finished:
		case <-ctx.Done():
			return nil
		}
	}
}

func fetch(ctx context.Context, url string) (Page, error) {
	select {
	case <-time.After(10 * time.Millisecond): // the time a request takes
	case <-ctx.Done():
	}
	return website(url), nil
}

func (c *crawl) parse(_ context.Context, p Page, emit typed.Emit[Page]) error {
	time.Sleep(time.Millisecond)
	emit(p)
	return nil
}

// follow sends the pages that were not seen before back to the fetchers.
func (c *crawl) follow(_ context.Context, p Page, emit typed.Emit[string]) error {
	for _, url := range p.Links {
		c.mu.Lock()
		seen := c.seen[url]
		c.seen[url] = true
		c.mu.Unlock()
		if seen {
			c.repeated.Add(1)
			continue
		}
		c.open.Add(2)
		emit(url)
	}
	c.done()
	return nil
}

func (c *crawl) index(context.Context, Page) error {
	c.indexed.Add(1)
	c.done()
	return nil
}

// done is called when a page was indexed, and when all of its links were followed.
func (c *crawl) done() {
	if c.open.Add(-1) == 0 {
		c.finished <- struct{}{}
	}
}

// show serves the dashboard on the port.
func show(port int, monitor *dashboard.Monitor) {
	http.Handle("/network/", http.StripPrefix("/network", monitor.Handler("crawler")))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("watch it on http://%s/network/, and stop it with Ctrl+C\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
}
