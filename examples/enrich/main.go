// Enrich reads orders from a file, adds customer details from an API, and writes the result to another file.
// Orders that can't be processed are written to a separate file with the reason.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/dashboard"
)

type Order struct {
	ID       int     `json:"id"`
	Customer string  `json:"customer"`
	Amount   float64 `json:"amount"`
}

type EnrichedOrder struct {
	Order
	Name string `json:"name"`
	Tier string `json:"tier"`
}

type Rejected struct {
	Item     any    `json:"item"`
	Reason   string `json:"reason"`
	Attempts int    `json:"attempts"`
}

func main() {
	serve := flag.Int("serve", 0, "process the same orders again and again, and show the pipeline on this port")
	flag.Parse()
	if err := run(*serve); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run(serve int) (err error) {
	api := newCustomerAPI()
	defer api.Close()

	if err = os.MkdirAll("bin", 0o755); err != nil {
		return err
	}
	enrichedFile, err := os.Create("bin/enriched.jsonl")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, enrichedFile.Close()) }()
	rejectedFile, err := os.Create("bin/rejected.jsonl")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rejectedFile.Close()) }()

	// Set the level to debug to see steps starting and stopping
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	p := pipe.New(
		// Orders in progress are finished when the process is told to stop
		glow.StopOnDone(),
		glow.StopGracetime(10*time.Second),
		glow.Logger(logger),
	)

	read := readLines("orders.csv")
	if serve > 0 {
		read = again(read)
		show(serve, p)
	}
	lines := pipe.Read(p, read, pipe.Key("read"))
	orders, badLines := pipe.TryMap(lines, parse, pipe.Key("parse"))
	enriched, badOrders := pipe.TryMap(orders, api.enrich, pipe.Key("enrich"),
		pipe.Replicas(8),
		pipe.Rate(20, 50*time.Millisecond),
		pipe.Retry(5, pipe.Exponential(10*time.Millisecond, 200*time.Millisecond)),
	)

	// Orders are written 10 at a time, but don't wait for longer than 100ms.
	// An error of writing a file is not handled, so it ends the run.
	pipe.Batch(enriched, 10, 100*time.Millisecond, pipe.Key("batch")).
		Capture(writeBatch[EnrichedOrder](enrichedFile), pipe.Key("write"))
	done := enriched.Count(pipe.Key("done"))

	rejected := pipe.MergeAs("rejected",
		badLines.Map(reject[string], pipe.Key("reject-line")),
		badOrders.Map(reject[Order], pipe.Key("reject-order")),
	)
	rejected.Capture(writeJSON[Rejected](rejectedFile), pipe.Key("write-rejected"))
	failed := rejected.Count(pipe.Key("failed"))

	if err = p.Draw("bin/network.gv"); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err = p.Run(ctx); err != nil {
		return err
	}
	logger.Info("orders processed", "enriched", done.Value(), "rejected", failed.Value(), "took", p.Uptime())
	for _, s := range p.Stats() {
		logger.Info("step", "key", s.Step, "in", s.In, "out", s.Out, "retries", s.Retries, "failed", s.Failed,
			"busy", s.Busy.Round(time.Microsecond), "waiting", s.Waiting.Round(time.Microsecond))
	}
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
	http.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("enrich", p)))
	addr := fmt.Sprintf("localhost:%d", port)
	fmt.Printf("watch it on http://%s/pipeline/, and stop it with Ctrl+C\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
}

func readLines(name string) func(context.Context, pipe.Emit[string]) error {
	return func(_ context.Context, emit pipe.Emit[string]) error {
		f, err := os.Open(name)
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
}

func parse(_ context.Context, line string, emit pipe.Emit[Order]) error {
	fields := strings.Split(line, ",")
	if len(fields) != 3 {
		return fmt.Errorf("%d fields, want 3", len(fields))
	}
	id, err := strconv.Atoi(fields[0])
	if err != nil {
		return fmt.Errorf("bad id: %w", err)
	}
	amount, err := strconv.ParseFloat(fields[2], 64)
	if err != nil {
		return fmt.Errorf("bad amount: %w", err)
	}
	emit(Order{ID: id, Customer: fields[1], Amount: amount})
	return nil
}

func reject[T any](_ context.Context, f pipe.Failed[T], emit pipe.Emit[Rejected]) error {
	emit(Rejected{Item: f.Item, Reason: f.Err.Error(), Attempts: f.Attempts})
	return nil
}

// writeBatch writes all the items with a single call, like a bulk insert to a database.
func writeBatch[T any](w io.Writer) func(context.Context, []T) error {
	return func(_ context.Context, items []T) error {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		for _, item := range items {
			if err := enc.Encode(item); err != nil {
				return err
			}
		}
		_, err := w.Write(buf.Bytes())
		return err
	}
}

func writeJSON[T any](w io.Writer) func(context.Context, T) error {
	enc := json.NewEncoder(w)
	return func(_ context.Context, v T) error {
		return enc.Encode(v)
	}
}
