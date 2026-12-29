// Workers runs a pipeline as two programs, in several processes that share queues. See workers.go for the programs.
//
// This file only starts everything on one machine: a server that stands for a hosted queue, three processes that transcribe,
// and two that store. It kills one of them, and checks that nothing is lost.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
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

// The server delivers a message again if nobody has extended its lease for this long.
const lease = time.Second

// programs has the program that each of the processes runs.
var programs = []string{"transcribe", "transcribe", "transcribe", "store", "store"}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// In your program, this is your own queue. See the guide to bring one.
	queue := func(name string) pipe.Queue { return queueserver.NewClient(flag.Arg(1)+"/"+name, lease) }
	serve := flag.Int("serve", 0, "go on to publish recordings, and show the pipeline of each process on this port and the next ones")
	first := flag.Int("first", 0, "port of the first process, used by the example itself")
	flag.Parse()

	var err error
	switch {
	case flag.NArg() == 0:
		err = demo(ctx, *serve)
	case flag.NArg() == 2 && flag.Arg(0) == "transcribe":
		err = transcribe(ctx, *serve, *first, queue("uploads"), queue("texts"))
	case flag.NArg() == 2 && flag.Arg(0) == "store":
		err = store(ctx, *serve, *first, queue("texts"))
	default:
		err = fmt.Errorf("usage: workers [transcribe|store <url of the queues>]")
	}
	if err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func demo(ctx context.Context, serve int) error {
	const recordings = 300
	uploads, texts := memqueue.New(), memqueue.New()
	mux := http.NewServeMux()
	mux.Handle("/uploads/", http.StripPrefix("/uploads", queueserver.New(uploads, lease)))
	mux.Handle("/texts/", http.StripPrefix("/texts", queueserver.New(texts, lease)))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go func() { _ = http.Serve(l, mux) }()

	if err := publish(ctx, uploads, 0, recordings); err != nil {
		return err
	}

	d := &database{stored: make(map[string]int)}
	var workers []*exec.Cmd
	for i, program := range programs {
		port := 0
		if serve > 0 {
			port = serve + i
		}
		w, err := d.start(port, serve, program, "http://"+l.Addr().String())
		if err != nil {
			return err
		}
		workers = append(workers, w)
	}
	defer func() {
		for _, w := range workers {
			if w.Process.Signal(syscall.SIGTERM) != nil {
				_ = w.Process.Kill() // not every system has signals
			}
		}
		d.reading.Wait()
	}()

	if serve > 0 {
		for n := recordings; publish(ctx, uploads, n, 1) == nil; n++ {
			time.Sleep(4 * time.Millisecond)
		}
		return nil
	}

	select {
	case <-time.After(300 * time.Millisecond):
	case <-ctx.Done():
		return nil
	}
	fmt.Println("killing a process that transcribes, the others take over its work")
	if err := workers[0].Process.Kill(); err != nil {
		return err
	}

	for uploads.Len()+texts.Len() > 0 {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return nil
		}
	}
	return d.check(recordings)
}

// database collects what the processes store.
type database struct {
	reading sync.WaitGroup
	mu      sync.Mutex
	stored  map[string]int
}

func (d *database) start(port, first int, program, url string) (*exec.Cmd, error) {
	w := exec.Command(os.Args[0], "-serve", fmt.Sprint(port), "-first", fmt.Sprint(first), program, url)
	w.Stderr = os.Stderr
	out, err := w.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := w.Start(); err != nil {
		return nil, err
	}
	d.reading.Go(func() {
		for lines := bufio.NewScanner(out); lines.Scan(); {
			id, ok := strings.CutPrefix(lines.Text(), "stored ")
			if !ok {
				fmt.Println(program+":", lines.Text())
				continue
			}
			d.mu.Lock()
			d.stored[id]++
			d.mu.Unlock()
		}
		_ = w.Wait()
	})
	return w, nil
}

func (d *database) check(want int) error {
	time.Sleep(50 * time.Millisecond) // the last lines may still be on the way
	d.mu.Lock()
	defer d.mu.Unlock()
	again := 0
	for _, n := range d.stored {
		again += n - 1
	}
	fmt.Printf("%d of %d transcripts are stored, %d came twice\n", len(d.stored), want, again)
	if len(d.stored) != want {
		return fmt.Errorf("%d transcripts are lost", want-len(d.stored))
	}
	return nil
}

// publish adds n recordings to the queue. It returns an error when ctx is done.
func publish(ctx context.Context, queue pipe.Queue, first, n int) error {
	for i := first; i < first+n; i++ {
		body, err := json.Marshal(Recording{Customer: fmt.Sprintf("c%d", i%10), Seconds: 20 + i%30})
		if err != nil {
			return err
		}
		if err := queue.Publish(ctx, pipe.Message{ID: fmt.Sprintf("r%d", i+1), Body: body}); err != nil {
			return err
		}
	}
	return nil
}

// show serves the dashboard of the pipeline on the port, with links to the ones of the other processes.
func show(port, first int, program string, p *pipe.Pipeline) {
	var links []dashboard.Option
	for i, name := range programs {
		links = append(links, dashboard.Link(fmt.Sprintf("%d: %s", i+1, name), fmt.Sprintf("http://localhost:%d/pipeline/", first+i)))
	}
	http.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("workers: "+program, p, links...)))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("watch it on http://%s/pipeline/\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
}
