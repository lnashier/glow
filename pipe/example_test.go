package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// from returns a function for Read that emits the given items.
func from[T any](items ...T) func(context.Context, pipe.Emit[T]) error {
	return func(_ context.Context, emit pipe.Emit[T]) error {
		for _, item := range items {
			if !emit(item) {
				return nil // the pipeline is stopping
			}
		}
		return nil
	}
}

func Example() {
	p := pipe.New()

	words := pipe.Read(p, func(_ context.Context, emit pipe.Emit[string]) error {
		for _, line := range []string{"a bb", "ccc dd e"} {
			if !emit(line) {
				return nil // the pipeline is stopping
			}
		}
		return nil
	}).Map(func(_ context.Context, line string, emit pipe.Emit[string]) error {
		for word := range strings.FieldsSeq(line) {
			emit(word)
		}
		return nil
	}, pipe.Replicas(4)) // process 4 lines at a time

	// Use a stream twice to send its data to two steps.
	total := words.Count()
	long := words.Filter(func(word string) bool { return len(word) > 1 }).Count()

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(total.Value(), "words,", long.Value(), "of them long")
	// Output: 5 words, 3 of them long
}

// Items that can't be processed go to a stream of their own, and the run goes on.
func ExampleTryMap() {
	p := pipe.New()
	numbers, failed := pipe.TryMap(pipe.Read(p, from("1", "two", "3")),
		func(_ context.Context, s string, emit pipe.Emit[int]) error {
			n, err := strconv.Atoi(s)
			if err != nil {
				return err
			}
			emit(n)
			return nil
		})
	good := numbers.Collect()
	bad := failed.Collect()

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("good:", good.Value())
	for _, f := range bad.Value() {
		fmt.Println("bad:", f.Item, "-", f.Err)
	}
	// Output:
	// good: [1 3]
	// bad: two - strconv.Atoi: parsing "two": invalid syntax
}

// The first two calls fail, and the third one succeeds.
func ExampleRetry() {
	calls := 0
	save := func(_ context.Context, order string) error {
		calls++
		if calls < 3 {
			return errors.New("database is busy")
		}
		fmt.Printf("saved %s with call %d\n", order, calls)
		return nil
	}

	p := pipe.New()
	pipe.Read(p, from("order-1")).
		Capture(save, pipe.Retry(5, pipe.Exponential(time.Millisecond, 100*time.Millisecond)))

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output: saved order-1 with call 3
}

// Retrying can't help with an unknown customer, so the function is called only once.
func ExamplePermanent() {
	p := pipe.New()
	failed := pipe.TryCapture(pipe.Read(p, from("nobody")), func(_ context.Context, customer string) error {
		return pipe.Permanent(fmt.Errorf("unknown customer %s", customer))
	}, pipe.Retry(5, nil))
	all := failed.Collect()

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	for _, f := range all.Value() {
		fmt.Println(f.Err, "- attempts:", f.Attempts)
	}
	// Output: unknown customer nobody - attempts: 1
}

// A batch is sent when it has 3 items. The last one is smaller, because the input ends.
func ExampleBatch() {
	p := pipe.New()
	pipe.Batch(pipe.Read(p, from(1, 2, 3, 4, 5, 6, 7)), 3, time.Minute).
		Capture(func(_ context.Context, batch []int) error {
			fmt.Println("insert", batch)
			return nil
		})

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// insert [1 2 3]
	// insert [4 5 6]
	// insert [7]
}

// Each customer gets a separate batch.
func ExampleBatchBy() {
	type order struct {
		customer string
		id       int
	}
	p := pipe.New()
	orders := pipe.Read(p, from(order{"ada", 1}, order{"alan", 2}, order{"ada", 3}, order{"alan", 4}, order{"ada", 5}))
	pipe.BatchBy(orders, func(o order) string { return o.customer }, 2, time.Minute).
		Capture(func(_ context.Context, b pipe.KeyBatch[string, order]) error {
			fmt.Println(b.Key, len(b.Items))
			return nil
		})

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// ada 2
	// alan 2
	// ada 1
}

// Two steps call the same API, so they share one limit of 100 calls per second.
func ExampleRate() {
	limit := pipe.Rate(100, time.Second)
	fetch := func(kind string) func(context.Context, int, pipe.Emit[string]) error {
		return func(_ context.Context, id int, emit pipe.Emit[string]) error {
			emit(fmt.Sprint(kind, " ", id))
			return nil
		}
	}

	p := pipe.New()
	ids := pipe.Read(p, from(1, 2))
	all := pipe.Merge(
		ids.Map(fetch("customer"), limit, pipe.Replicas(8)),
		ids.Map(fetch("orders"), limit),
	).Collect()

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	for _, s := range slices.Sorted(slices.Values(all.Value())) {
		fmt.Println(s)
	}
	// Output:
	// customer 1
	// customer 2
	// orders 1
	// orders 2
}

// Stats shows how much each step has done, and where its time went.
func ExamplePipeline_Stats() {
	p := pipe.New()
	pipe.Read(p, from(1, 2, 3, 4), pipe.Key("read")).
		Filter(func(n int) bool { return n%2 == 0 }, pipe.Key("even")).
		Capture(func(context.Context, int) error { return nil }, pipe.Key("store"))

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	for _, s := range p.Stats() {
		fmt.Println(s.Step, "in:", s.In, "out:", s.Out)
	}
	// Output:
	// read in: 0 out: 4
	// even in: 4 out: 2
	// store in: 2 out: 0
}

// A service runs until its context is done, then finishes the items in progress. In a real one, the context comes from
// signal.NotifyContext.
func ExamplePipeline_Run_service() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(10*time.Second))
	received, stored := 0, 0
	pipe.Read(p, func(ctx context.Context, emit pipe.Emit[int]) error {
		for ctx.Err() == nil {
			received++
			emit(received)
		}
		return nil
	}).Capture(func(context.Context, int) error {
		stored++
		if stored == 100 {
			cancel() // the process is told to exit
		}
		return nil
	})

	err := p.Run(ctx)
	fmt.Println("error:", err)
	fmt.Println("everything stored:", received == stored)
	// Output:
	// error: <nil>
	// everything stored: true
}

// The input has no end. Read is told to stop once there are enough items.
func ExampleStream_Take() {
	p := pipe.New()
	squares := pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
		for n := 1; emit(n); n++ {
		}
		return nil
	}).Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
		emit(n * n)
		return nil
	}).Take(5).Collect()

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(squares.Value())
	// Output: [1 4 9 16 25]
}

// The step is slow with the first item. The others wait in the buffer, so printing doesn't have to wait for it.
func ExampleBuffer() {
	p := pipe.New()
	items := pipe.Read(p, from(1, 2, 3))
	printed := make(chan struct{})

	items.Capture(func(_ context.Context, n int) error {
		fmt.Println("print", n)
		if n == 3 {
			close(printed)
		}
		return nil
	})
	items.Capture(func(_ context.Context, n int) error {
		if n == 1 {
			<-printed
		}
		return nil
	}, pipe.Buffer(10))

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// print 1
	// print 2
	// print 3
}

// memoryQueue is a Source that delivers items again until they are acknowledged.
type memoryQueue chan pipe.Delivery[string]

func (q memoryQueue) publish(item string, attempt int) {
	q <- pipe.Delivery[string]{
		Item:    item,
		ID:      "line-1",
		Attempt: attempt,
		Ack: func(context.Context) error {
			fmt.Println(item, "is done")
			return nil
		},
		Release: func(context.Context, pipe.Redelivery) error {
			q.publish(item, attempt+1)
			return nil
		},
	}
}

func (q memoryQueue) Receive(ctx context.Context, emit func(pipe.Delivery[string]) bool) error {
	for {
		select {
		case d := <-q:
			if !emit(d) {
				q <- d // not accepted
				return nil
			}
		case <-ctx.Done():
			return nil
		}
	}
}

func ExampleConsume() {
	queue := make(memoryQueue, 10)
	queue.publish("order", 1)

	p := pipe.New(glow.StopGracetime(time.Second))
	calls := 0
	unstored := pipe.TryCapture(pipe.Consume(p, queue), func(_ context.Context, order string) error {
		calls++
		if calls == 1 {
			fmt.Println("database is down")
			return errors.New("database is down")
		}
		fmt.Println(order, "is stored")
		go p.Stop()
		return nil
	})
	unstored.Redeliver(nil)

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// database is down
	// order is stored
	// order is done
}

func ExampleDeliveryOf() {
	queue := make(memoryQueue, 10)
	queue.publish("a b", 1)

	p := pipe.New()
	pipe.Consume(p, queue).Take(1).Map(func(_ context.Context, line string, emit pipe.Emit[string]) error {
		for word := range strings.FieldsSeq(line) {
			emit(word)
		}
		return nil
	}, pipe.Key("split")).Capture(func(ctx context.Context, word string) error {
		id, attempt := pipe.DeliveryOf(ctx)
		fmt.Println(word, id, attempt)
		return nil
	})

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// a line-1/split.0 1
	// b line-1/split.1 1
	// a b is done
}

// Order is used by the examples with queues.
type Order struct {
	ID     string
	Amount int
}

func ExampleDecode() {
	ctx := context.Background()
	queue := memqueue.New()
	_ = queue.Publish(ctx,
		pipe.Message{ID: "m1", Body: []byte(`{"ID": "o1", "Amount": 5}`)},
		pipe.Message{ID: "m2", Body: []byte(`not JSON`)},
	)

	p := pipe.New()
	messages := pipe.Consume(p, queue).Take(2) // so that the example ends
	orders, unreadable := pipe.Decode(messages, pipe.JSON[Order]())
	good, bad := orders.Collect(), unreadable.Collect()

	if err := p.Run(ctx); err != nil {
		fmt.Println(err)
	}
	fmt.Println(good.Value()[0].ID, good.Value()[0].Amount)
	fmt.Println("unreadable:", bad.Value()[0].Item.ID)
	// Output:
	// o1 5
	// unreadable: m2
}

func ExampleThrough() {
	p := pipe.New(glow.StopGracetime(time.Second))
	lines := pipe.Read(p, from("a", "b"))
	transcribed := lines.Map(func(_ context.Context, line string, emit pipe.Emit[string]) error {
		emit("text of " + line) // imagine that this is expensive
		return nil
	})

	// The results are in the queue from here on, so a crash doesn't repeat the step above. Use a queue that survives a crash.
	texts, unreadable := pipe.Through(transcribed, memqueue.New(), pipe.JSON[string]())
	unreadable.Capture(func(_ context.Context, f pipe.Failed[pipe.Message]) error { return f.Err })

	stored := 0
	texts.Capture(func(_ context.Context, text string) error {
		fmt.Println(text)
		if stored++; stored == 2 {
			go p.Stop() // more messages could come, so the run doesn't end by itself
		}
		return nil
	})

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// text of a
	// text of b
}

func ExampleMaxDeliveries() {
	queue := make(memoryQueue, 10)
	queue.publish("healthy", 1)
	queue.publish("poison", 4) // three processes have crashed already

	p := pipe.New()
	fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, queue).Take(2), 3)
	good, bad := fresh.Collect(), exhausted.Collect()

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	fmt.Println(good.Value())
	fmt.Println(bad.Value()[0].Item, bad.Value()[0].Err)
	// Unordered output:
	// healthy is done
	// poison is done
	// [healthy]
	// poison delivered too many times
}

func ExampleVersions() {
	ctx := context.Background()
	newCodec := pipe.Versions(pipe.JSON[Order](), "2", "1") // writes 2, reads 2 and 1
	oldCodec := pipe.Versions(pipe.JSON[Order](), "1")

	queue := memqueue.New()
	m, _ := pipe.NewMessage(ctx, newCodec, Order{ID: "o1"})
	_ = queue.Publish(ctx, m)

	// An old process can't read it. In a service, give it back with Redeliver, so that a new process gets it.
	p := pipe.New()
	orders, unreadable := pipe.Decode(pipe.Consume(p, queue).Take(1), oldCodec)
	orders.Count()
	failed := unreadable.Collect()
	if err := p.Run(ctx); err != nil {
		fmt.Println(err)
	}
	err := failed.Value()[0].Err
	fmt.Println(err, errors.Is(err, pipe.ErrVersion))
	// Output:
	// unknown version: "2" true
}

func ExamplePipeline_RunParts() {
	// Every process builds the same pipeline
	build := func(queue pipe.Queue) *pipe.Pipeline {
		p := pipe.New(glow.StopGracetime(time.Second))
		numbers := pipe.Read(p, from(1, 2, 3), pipe.Part("first"))
		saved, unreadable := pipe.Through(numbers, queue, pipe.JSON[int](), pipe.Part("second"))
		unreadable.Capture(func(_ context.Context, f pipe.Failed[pipe.Message]) error { return f.Err })
		sum, received := 0, 0
		saved.Capture(func(_ context.Context, n int) error {
			sum += n
			if received++; received == 3 {
				fmt.Println("sum", sum)
				go p.Stop()
			}
			return nil
		})
		return p
	}

	ctx := context.Background()
	queue := memqueue.New() // processes on different machines need a queue that they can share
	if err := build(queue).RunParts(ctx, "first"); err != nil {
		fmt.Println(err)
	}
	fmt.Println(queue.Len(), "messages are waiting")
	if err := build(queue).RunParts(ctx, "second"); err != nil {
		fmt.Println(err)
	}
	// Output:
	// 3 messages are waiting
	// sum 6
}

// tokens is a Limiter for one process. To share a limit between machines, ask a server in Wait.
type tokens chan struct{}

func (t tokens) Wait(ctx context.Context) error {
	select {
	case <-t:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func ExampleRateLimiter() {
	limiter := make(tokens)
	go func() {
		for range 3 {
			time.Sleep(time.Millisecond)
			limiter <- struct{}{}
		}
	}()

	p := pipe.New()
	pipe.Read(p, from("a", "b", "c")).Capture(func(_ context.Context, s string) error {
		fmt.Println("call", s)
		return nil
	}, pipe.RateLimiter(limiter))

	if err := p.Run(context.Background()); err != nil {
		fmt.Println(err)
	}
	// Output:
	// call a
	// call b
	// call c
}

func ExamplePartitionBy() {
	type Order struct {
		Customer string
		Amount   int
	}
	customerOf := func(o Order) string { return o.Customer }

	p := pipe.New(glow.StopGracetime(time.Minute))
	orders := pipe.Read(p, func(_ context.Context, emit pipe.Emit[Order]) error {
		for i := range 6 {
			emit(Order{[]string{"ann", "bob"}[i%2], i})
		}
		return nil
	})
	// In a real program, several processes share this queue. All the orders of a customer go to the same one
	saved, unreadable := pipe.Through(orders, memqueue.New(), pipe.JSON[Order](), pipe.PartitionBy(customerOf))
	unreadable.Capture(func(_ context.Context, f pipe.Failed[pipe.Message]) error { return f.Err })

	batches := 0
	pipe.BatchBy(saved, customerOf, 3, time.Minute).Capture(func(_ context.Context, b pipe.KeyBatch[string, Order]) error {
		fmt.Println(b.Key, len(b.Items))
		if batches++; batches == 2 {
			go p.Stop()
		}
		return nil
	})
	if err := p.Run(context.Background()); err != nil {
		fmt.Println("err:", err)
	}
	// Unordered output:
	// ann 3
	// bob 3
}
