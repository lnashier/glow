// Parts runs one pipeline twice: in a single process, and spread over several ones. See pipeline.go for the pipeline.
//
// This file starts the processes on one machine, and a server that stands for a hosted queue and a shared rate limit. It checks
// that the result is the same both times.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/internal/queueserver"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

const (
	photos = 100
	lease  = time.Second
)

// several has the part that each of the processes runs.
var several = []string{"resize", "resize", "store", "store"}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	serve := flag.Int("serve", 0, "go on to publish photos, and show the pipeline of each process on this port and the next ones")
	first := flag.Int("first", 0, "port of the first process, used by the example itself")
	flag.Parse()

	var err error
	switch {
	case flag.NArg() == 0 && *serve > 0:
		_, err = run(ctx, *serve, several...)
	case flag.NArg() == 0:
		err = demo(ctx)
	case flag.NArg() == 2:
		err = worker(ctx, *serve, *first, flag.Arg(0), flag.Arg(1))
	default:
		err = fmt.Errorf("usage: parts [<url of the server> all|<part>]")
	}
	if err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

// worker is a process that runs the pipeline, or a part of it.
func worker(ctx context.Context, serve, first int, url, part string) error {
	// In your program, these are your own
	queues := Queues{
		Photos:   queueserver.NewClient(url+"/photos", lease),
		Previews: queueserver.NewClient(url+"/previews", lease),
	}
	p := newPipeline(queues, queueserver.NewLimitClient(url+"/limit"))
	if serve > 0 {
		show(serve, first, part, p)
	}
	if part == "all" {
		return p.Run(ctx)
	}
	return p.RunParts(ctx, part)
}

func demo(ctx context.Context) error {
	one, err := run(ctx, 0, "all")
	if err != nil {
		return err
	}
	spread, err := run(ctx, 0, several...)
	if err != nil || ctx.Err() != nil {
		return err
	}
	if len(one) != photos || !maps.Equal(one, spread) {
		return fmt.Errorf("results differ: %d and %d previews", len(one), len(spread))
	}
	fmt.Println("the results are the same")
	return nil
}

// run starts a process for each of the parts, and returns what they have stored. With a port in serve, it goes on until ctx is
// done.
func run(ctx context.Context, serve int, parts ...string) (map[string]string, error) {
	in, middle := memqueue.New(), memqueue.New()
	mux := http.NewServeMux()
	mux.Handle("/photos/", http.StripPrefix("/photos", queueserver.New(in, lease)))
	mux.Handle("/previews/", http.StripPrefix("/previews", queueserver.New(middle, lease)))
	mux.Handle("/limit", queueserver.NewLimitServer(50, 200*time.Millisecond))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer l.Close()
	go func() { _ = http.Serve(l, mux) }()

	if err := publish(ctx, in, 0, photos); err != nil {
		return nil, err
	}

	var mu sync.Mutex
	stored := make(map[string]string)
	var workers []*exec.Cmd
	var reading sync.WaitGroup
	defer func() {
		for _, w := range workers {
			if w.Process.Signal(syscall.SIGTERM) != nil {
				_ = w.Process.Kill() // not every system has signals
			}
		}
		reading.Wait()
	}()
	begin := time.Now()
	for i, part := range parts {
		port := 0
		if serve > 0 {
			port = serve + i
		}
		w := exec.Command(os.Args[0], "-serve", fmt.Sprint(port), "-first", fmt.Sprint(serve), "http://"+l.Addr().String(), part)
		w.Stderr = os.Stderr
		out, err := w.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := w.Start(); err != nil {
			return nil, err
		}
		workers = append(workers, w)
		reading.Go(func() {
			for lines := bufio.NewScanner(out); lines.Scan(); {
				f := strings.Fields(lines.Text())
				if len(f) != 3 || f[0] != "stored" {
					fmt.Println(part+":", lines.Text())
					continue
				}
				mu.Lock()
				stored[f[1]] = f[2]
				mu.Unlock()
			}
			_ = w.Wait()
		})
	}
	if serve > 0 {
		for n := photos; publish(ctx, in, n, 1) == nil; n++ {
			time.Sleep(5 * time.Millisecond)
		}
		return nil, nil
	}
	for in.Len()+middle.Len() > 0 {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return nil, nil
		}
	}
	time.Sleep(50 * time.Millisecond) // the last lines may still be on the way
	mu.Lock()
	defer mu.Unlock()
	fmt.Printf("%d previews stored by processes that run %v, in %s\n", len(stored), parts, time.Since(begin).Round(100*time.Millisecond))
	return maps.Clone(stored), nil
}

// publish adds n photos to the queue. It returns an error when ctx is done.
func publish(ctx context.Context, queue pipe.Queue, first, n int) error {
	for i := first; i < first+n; i++ {
		body, err := json.Marshal(Photo{Name: fmt.Sprintf("photo%d.jpg", i+1), Pixels: 1000 * (i + 1)})
		if err != nil {
			return err
		}
		if err := queue.Publish(ctx, pipe.Message{ID: fmt.Sprintf("p%d", i+1), Body: body}); err != nil {
			return err
		}
	}
	return nil
}

// show serves the dashboard of the pipeline on the port, with links to the ones of the other processes.
func show(port, first int, part string, p *pipe.Pipeline) {
	var links []dashboard.Option
	for i, name := range several {
		links = append(links, dashboard.Link(fmt.Sprintf("%d: %s", i+1, name), fmt.Sprintf("http://localhost:%d/pipeline/", first+i)))
	}
	http.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("parts: "+part, p, links...)))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("watch it on http://%s/pipeline/\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
}
