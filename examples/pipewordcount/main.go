package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/dashboard"
)

func main() {
	serve := flag.Int("serve", 0, "count the same file again and again, and show the pipeline on this port")
	flag.Parse()
	if err := run(*serve); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run(serve int) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(time.Second))

	read := readLines
	if serve > 0 {
		read = again(readLines)
		show(serve, p)
	}

	// Lines are shared between four replicas
	words := pipe.Read(p, read, pipe.Key("lines")).
		Map(splitWords, pipe.Key("words"), pipe.Replicas(4))

	// Both steps receive all the words
	total := words.Count(pipe.Key("total"))
	tests := words.
		Filter(func(word string) bool { return strings.HasPrefix(word, "test") }, pipe.Key("tests")).
		Count(pipe.Key("total-tests"))

	if err := p.Draw("bin/network.gv"); err != nil {
		return err
	}
	if err := p.Run(ctx); err != nil {
		return err
	}
	fmt.Println("Words:", total.Value())
	fmt.Println("Words starting with test:", tests.Value())
	return p.Draw("bin/network-tally.gv")
}

// again calls read again and again until the pipeline is stopped, so that there is something to watch.
func again(read func(context.Context, pipe.Emit[string]) error) func(context.Context, pipe.Emit[string]) error {
	return func(ctx context.Context, emit pipe.Emit[string]) error {
		for ctx.Err() == nil {
			if err := read(ctx, emit); err != nil {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
}

// show serves the dashboard of the pipeline on the port.
func show(port int, p *pipe.Pipeline) {
	http.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("pipewordcount", p)))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("watch it on http://%s/pipeline/, and stop it with Ctrl+C\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
}

func readLines(_ context.Context, emit pipe.Emit[string]) error {
	f, err := os.Open("test.txt")
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if !emit(scanner.Text()) {
			return nil
		}
	}
	return scanner.Err()
}

func splitWords(_ context.Context, line string, emit pipe.Emit[string]) error {
	for word := range strings.FieldsSeq(line) {
		if !emit(word) {
			return nil
		}
	}
	return nil
}
