// Sqs is a service with queues in Amazon SQS. It reads usage events from a queue, adds the price for each account, and stores them with
// the totals of the account.
//
// This file starts three processes of the service, kills one of them, and checks that every event is counted once. The adapter for SQS
// is in queue.go and publish.go, and the service in service.go.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/pipe"
)

const (
	processes = 3
	accounts  = 20

	// lease is short, so that the events of the killed process come again soon. Use 30 seconds or more in a real service.
	lease = 5 * time.Second
	// patience is how long the example waits for the next event.
	patience = 30 * time.Second
)

func main() {
	events := flag.Int("events", 2000, "number of events")
	serve := flag.Int("serve", 0, "go on to publish events, and show the pipeline of each process on this port and the next ones")
	var w worker
	flag.StringVar(&w.store, "store", "", "address of the store, used by the example itself")
	flag.StringVar(&w.incoming, "incoming", "", "URL of the first queue, used by the example itself")
	flag.StringVar(&w.priced, "priced", "", "URL of the second queue, used by the example itself")
	flag.IntVar(&w.first, "first", 0, "port of the first process, used by the example itself")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	run := func() error { return demo(ctx, *events, *serve) }
	if w.store != "" {
		w.port = *serve
		run = func() error { return w.run(ctx) }
	}
	if err := run(); err != nil && ctx.Err() == nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

// worker is one process of the service.
type worker struct {
	store, incoming, priced string
	port, first             int
}

func (w worker) run(ctx context.Context) error {
	// If the main process is gone, even without a word, there is nothing left to do. Asking SQS for messages would cost money forever
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()

	client, err := connect(ctx)
	if err != nil {
		return err
	}
	incoming, err := NewQueue(client, w.incoming, lease)
	if err != nil {
		return err
	}
	priced, err := NewQueue(client, w.priced, lease)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil)).With("process", os.Getpid())
	p := newPipeline(logger, incoming, priced, &storeClient{w.store, &http.Client{Timeout: 10 * time.Second}})
	if w.port > 0 {
		show(w.port, w.first, p)
	}
	supervise(ctx, logger, p)
	return nil
}

func (w worker) start() (*exec.Cmd, error) {
	c := exec.Command(os.Args[0], "-store", w.store, "-incoming", w.incoming, "-priced", w.priced, "-serve", fmt.Sprint(w.port), "-first", fmt.Sprint(w.first))
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if _, err := c.StdinPipe(); err != nil { // it is closed when this process ends
		return nil, err
	}
	return c, c.Start()
}

func demo(ctx context.Context, events, serve int) (err error) {
	client, err := connect(ctx)
	if err != nil {
		return err
	}
	// The order at the end matters: first the processes stop, as they still need the store and the queues
	incoming, clean, err := newQueue(ctx, client, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, clean()) }()
	priced, clean2, err := newQueue(ctx, client, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, clean2()) }()

	s := newStore()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer l.Close()
	go func() { _ = http.Serve(l, s.handler()) }()

	var workers []*exec.Cmd
	defer func() { err = errors.Join(err, stop(workers)) }()
	for i := range processes {
		w := worker{store: "http://" + l.Addr().String(), incoming: incoming.url, priced: priced.url, first: serve}
		if serve > 0 {
			w.port = serve + i
		}
		c, err := w.start()
		if err != nil {
			return err
		}
		workers = append(workers, c)
	}

	if serve > 0 {
		for first := 0; ctx.Err() == nil; first += 50 {
			if _, err := publish(ctx, incoming, first, 50); err != nil && ctx.Err() == nil {
				fmt.Println("err:", err) // SQS may be down for a moment
			}
			sleep(ctx, 100*time.Millisecond)
		}
		return nil
	}

	begin := time.Now()
	want, err := publish(ctx, incoming, 0, events)
	if err != nil {
		return err
	}
	if err := s.wait(ctx, events/10); err != nil { // so that the process has something to lose
		return err
	}
	fmt.Printf("%d of %d events are done, killing process %d\n", s.count(), events, workers[0].Process.Pid)
	if err := workers[0].Process.Kill(); err != nil {
		return err
	}
	_ = workers[0].Wait()
	workers = workers[1:]
	if err := s.wait(ctx, events); err != nil {
		return err
	}
	fmt.Printf("all are done after %v\n", time.Since(begin).Round(100*time.Millisecond))
	if err := s.check(want); err != nil {
		return err
	}
	fmt.Println("every event is counted once")
	return nil
}

// newQueue creates a queue, and returns a function to delete it.
func newQueue(ctx context.Context, client *sqs.Client, fifo bool) (*Queue, func() error, error) {
	url, err := createQueue(ctx, client, "glow-example-", fifo)
	if err != nil {
		return nil, nil, err
	}
	clean := func() error { return deleteQueue(client, url) }
	q, err := NewQueue(client, url, lease)
	if err != nil {
		return nil, nil, errors.Join(err, clean())
	}
	return q, clean, nil
}

// stop lets the processes finish the events in progress.
func stop(workers []*exec.Cmd) (err error) {
	for _, w := range workers {
		if w.Process.Signal(syscall.SIGTERM) != nil {
			_ = w.Process.Kill() // not every system has signals
		}
	}
	for _, w := range workers {
		if e := w.Wait(); e != nil {
			err = errors.Join(err, fmt.Errorf("process %d: %w", w.Process.Pid, e))
		}
	}
	return err
}

// wait returns when n events are stored or rejected. SQS can't tell exactly how many messages a queue has.
func (s *store) wait(ctx context.Context, n int) error {
	last, since := s.count(), time.Now()
	for last < n {
		if sleep(ctx, 20*time.Millisecond); ctx.Err() != nil {
			return ctx.Err()
		}
		if now := s.count(); now > last {
			last, since = now, time.Now()
		}
		if time.Since(since) > patience {
			return fmt.Errorf("only %d of %d events are done, and no other one for %v", last, n, patience)
		}
	}
	return nil
}

// totals is what the store should have in the end.
type totals struct {
	events, rejected int
	units            int64
}

func accountName(i int) string { return fmt.Sprintf("a%d", i%accounts) }

// publish adds events to the queue. Some of them can't be processed, and some are published twice.
func publish(ctx context.Context, q pipe.Queue, first, n int) (want totals, err error) {
	var all []pipe.Message
	for i := first; i < first+n; i++ {
		e := Event{ID: fmt.Sprintf("e%d", i), Account: accountName(i), Units: int64(1 + i%9)}
		if i%100 == 7 {
			e.Account = "closed"
		}
		body, err := json.Marshal(e)
		if err != nil {
			return want, err
		}
		if i%100 == 8 {
			body = body[:len(body)/2]
		}
		if i%100 == 7 || i%100 == 8 {
			want.rejected++
		} else {
			want.events++
			want.units += e.Units
		}
		m := pipe.Message{ID: e.ID, Body: body}
		all = append(all, m)
		if i%50 == 0 {
			all = append(all, m)
		}
	}
	return want, q.Publish(ctx, all...)
}

// show serves the dashboard of the pipeline on the port, with links to the ones of the other processes.
func show(port, first int, p *pipe.Pipeline) {
	var links []dashboard.Option
	for i := range processes {
		links = append(links, dashboard.Link(fmt.Sprintf("process %d", i+1), fmt.Sprintf("http://localhost:%d/pipeline/", first+i)))
	}
	name := fmt.Sprintf("sqs, process %d", port-first+1)
	http.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler(name, p, links...)))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("process %d, watch it on http://%s/pipeline/, stop it with: kill -9 %d\n", port-first+1, addr, os.Getpid())
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
}
