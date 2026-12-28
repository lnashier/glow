// Package queuetest tests implementations of [pipe.Queue].
//
// Call [Run] from a test of your queue:
//
//	func TestQueue(t *testing.T) {
//		queuetest.Run(t, func(t *testing.T) pipe.Queue {
//			q := open(t.TempDir())
//			t.Cleanup(func() { q.Close() })
//			return q
//		})
//	}
//
// If the queue is a [pipe.KeyedQueue], call [RunKeyed] too.
package queuetest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

const (
	// patience is how long a test waits for something that should happen.
	patience = 20 * time.Second
	// quiet is how long a test waits to see that something doesn't happen.
	quiet = 100 * time.Millisecond
)

// Run runs all tests. open returns a new, empty queue for each of them. It can use t.Cleanup to close the queue.
//
// The tests accept what a [pipe.Source] may do: a queue may count no attempts, or all of them, and may ignore how long to wait
// before a message is delivered again. Messages in progress must stay hidden for at least a few seconds.
func Run(t *testing.T, open func(t *testing.T) pipe.Queue) {
	for _, tc := range []struct {
		name string
		test func(*testing.T, pipe.Queue)
	}{
		{"Content", testContent},
		{"BodyIsCopied", testBodyIsCopied},
		{"SetsID", testSetsID},
		{"Empty", testEmpty},
		{"Ack", testAck},
		{"Release", testRelease},
		{"ReleaseLater", testReleaseLater},
		{"Refused", testRefused},
		{"SettledAfterReceive", testSettledAfterReceive},
		{"HiddenWhileInProgress", testHidden},
		{"WaitsForMessages", testWaits},
		{"Concurrent", testConcurrent},
		{"Pipeline", testPipeline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.test(t, open(t))
		})
	}
}

type delivery = pipe.Delivery[pipe.Message]

func publish(t *testing.T, q pipe.Queue, messages ...pipe.Message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := q.Publish(ctx, messages...); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

// receive accepts n messages, and returns after Receive has. It fails if they don't arrive.
func receive(t *testing.T, q pipe.Queue, n int) []delivery {
	t.Helper()
	got := receiveFor(t, q, n, patience)
	if len(got) < n {
		t.Fatalf("got %d messages, want %d", len(got), n)
	}
	return got
}

// receiveFor accepts up to n messages until the time is up.
func receiveFor(t *testing.T, q pipe.Queue, n int, d time.Duration) []delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var mu sync.Mutex
	var got []delivery
	done := make(chan error, 1)
	go func() {
		done <- q.Receive(ctx, func(d delivery) bool {
			mu.Lock()
			defer mu.Unlock()
			if len(got) == n || ctx.Err() != nil {
				return false
			}
			got = append(got, d)
			if len(got) == n {
				cancel()
			}
			return true
		})
	}()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, ctx.Err()) {
			t.Fatalf("receive: %v", err)
		}
	case <-time.After(d + patience):
		t.Fatal("Receive doesn't return after its context is done")
	}
	mu.Lock()
	defer mu.Unlock()
	return got
}

func ack(t *testing.T, all ...delivery) {
	t.Helper()
	for _, d := range all {
		if err := d.Ack(context.Background()); err != nil {
			t.Fatalf("ack of %s: %v", d.ID, err)
		}
	}
}

func release(t *testing.T, r pipe.Redelivery, all ...delivery) {
	t.Helper()
	for _, d := range all {
		if err := d.Release(context.Background(), r); err != nil {
			t.Fatalf("release of %s: %v", d.ID, err)
		}
	}
}

func empty(t *testing.T, q pipe.Queue) {
	t.Helper()
	if got := receiveFor(t, q, 1, quiet); len(got) > 0 {
		t.Errorf("%s was delivered, but nothing should be left", got[0].ID)
	}
}

func numbered(from, n int) []pipe.Message {
	all := make([]pipe.Message, n)
	for i := range all {
		all[i] = pipe.Message{ID: fmt.Sprintf("m%d", from+i), Body: []byte("body")}
	}
	return all
}

func testContent(t *testing.T, q pipe.Queue) {
	want := []pipe.Message{
		{ID: "all", Key: "key", Headers: map[string]string{"a": "1", "b": ""}, Body: []byte("body")},
		{ID: "order-17/split.0", Body: []byte{0, 1, '\n', 255}},
		{ID: "ünïcode \n", Key: "a/b", Body: []byte("x")},
		{ID: "no body"},
		{ID: "large", Body: slices.Repeat([]byte("0123456789"), 10_000)},
	}
	publish(t, q, want...)
	for _, d := range receive(t, q, len(want)) {
		i := slices.IndexFunc(want, func(m pipe.Message) bool { return m.ID == d.ID })
		if i < 0 {
			t.Errorf("got ID %q, which was not published", d.ID)
			continue
		}
		m := want[i]
		if d.Item.ID != d.ID || d.Item.Key != m.Key || !slices.Equal(d.Item.Body, m.Body) || !maps.Equal(d.Item.Headers, m.Headers) {
			t.Errorf("%q: content has changed: key %q, headers %v, %d bytes", m.ID, d.Item.Key, d.Item.Headers, len(d.Item.Body))
		}
		if d.Attempt < 0 || d.Attempt > 1 {
			t.Errorf("%q: first delivery has attempt %d", m.ID, d.Attempt)
		}
		ack(t, d)
	}
}

func testBodyIsCopied(t *testing.T, q pipe.Queue) {
	body, headers := []byte("before"), map[string]string{"a": "before"}
	publish(t, q, pipe.Message{ID: "1", Headers: headers, Body: body})
	copy(body, "after!")
	headers["a"] = "after!"
	d := receive(t, q, 1)[0]
	if string(d.Item.Body) != "before" || d.Item.Headers["a"] != "before" {
		t.Error("the queue has kept the body or the headers instead of a copy")
	}
	// The receiver owns what it gets, too
	copy(d.Item.Body, "after!")
	release(t, pipe.Redelivery{}, d)
	if d := receive(t, q, 1)[0]; string(d.Item.Body) != "before" {
		t.Error("a change made by the receiver was delivered")
	}
}

func testSetsID(t *testing.T, q pipe.Queue) {
	publish(t, q, pipe.Message{Body: []byte("a")}, pipe.Message{Body: []byte("b")})
	got := receive(t, q, 2)
	if got[0].ID == "" || got[0].ID == got[1].ID {
		t.Errorf("got IDs %q and %q", got[0].ID, got[1].ID)
	}
	ids := []string{got[0].ID, got[1].ID}
	release(t, pipe.Redelivery{}, got...)
	for _, d := range receive(t, q, 2) {
		if !slices.Contains(ids, d.ID) {
			t.Errorf("ID has changed to %q, it was one of %q", d.ID, ids)
		}
	}
}

func testEmpty(t *testing.T, q pipe.Queue) {
	publish(t, q)
	empty(t, q)
}

func testAck(t *testing.T, q pipe.Queue) {
	publish(t, q, numbered(0, 3)...)
	got := receive(t, q, 3)
	ack(t, got[0], got[2])
	release(t, pipe.Redelivery{}, got[1])
	again := receive(t, q, 1)[0]
	if again.ID != got[1].ID {
		t.Errorf("got %s again, want %s", again.ID, got[1].ID)
	}
	ack(t, again)
	empty(t, q)
}

func testRelease(t *testing.T, q pipe.Queue) {
	publish(t, q, numbered(0, 1)...)
	d := receive(t, q, 1)[0]
	counts := d.Attempt == 1
	for i, uncounted := range []bool{false, false, true} {
		release(t, pipe.Redelivery{Uncounted: uncounted}, d)
		next := receive(t, q, 1)[0]
		want := d.Attempt
		if counts && !uncounted {
			want++
		}
		if next.ID != d.ID || next.Attempt != want && !(uncounted && counts && next.Attempt == want+1) {
			t.Errorf("delivery %d: got %s with attempt %d, want %s with attempt %d", i+2, next.ID, next.Attempt, d.ID, want)
		}
		d = next
	}
	ack(t, d)
	empty(t, q)
}

func testReleaseLater(t *testing.T, q pipe.Queue) {
	publish(t, q, numbered(0, 1)...)
	release(t, pipe.Redelivery{After: quiet}, receive(t, q, 1)...)
	// Others don't wait for it
	publish(t, q, numbered(1, 1)...)
	ids := make(map[string]bool)
	for range 2 {
		d := receive(t, q, 1)[0]
		ids[d.ID] = true
		ack(t, d)
	}
	if !ids["m0"] || !ids["m1"] {
		t.Errorf("got %v, want m0 and m1", ids)
	}
	empty(t, q)
}

func testRefused(t *testing.T, q pipe.Queue) {
	publish(t, q, numbered(0, 3)...)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	refused := false
	err := q.Receive(ctx, func(delivery) bool {
		if refused {
			t.Error("emit was called again after it has returned false")
		}
		refused = true
		cancel()
		return false
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !refused {
		t.Fatal("nothing was delivered")
	}
	ack(t, receive(t, q, 3)...)
	empty(t, q)
}

func testSettledAfterReceive(t *testing.T, q pipe.Queue) {
	publish(t, q, numbered(0, 20)...)
	// Receive has returned already
	got := receive(t, q, 20)
	var wg sync.WaitGroup
	for i, d := range got {
		wg.Go(func() {
			if i%2 == 0 {
				if err := d.Ack(context.Background()); err != nil {
					t.Error(err)
				}
				return
			}
			if err := d.Release(context.Background(), pipe.Redelivery{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	again := receive(t, q, 10)
	for _, d := range again {
		i := slices.IndexFunc(got, func(o delivery) bool { return o.ID == d.ID })
		if i%2 == 0 {
			t.Errorf("%s was acknowledged, but delivered again", d.ID)
		}
	}
	ack(t, again...)
	empty(t, q)
}

func testHidden(t *testing.T, q pipe.Queue) {
	publish(t, q, numbered(0, 2)...)
	first := receive(t, q, 1)
	second := receive(t, q, 1)
	if first[0].ID == second[0].ID {
		t.Errorf("%s was delivered twice at the same time", first[0].ID)
	}
	empty(t, q)
	ack(t, first[0], second[0])
}

func testWaits(t *testing.T, q pipe.Queue) {
	time.AfterFunc(quiet, func() {
		if err := q.Publish(context.Background(), numbered(0, 1)...); err != nil {
			t.Error(err)
		}
	})
	ack(t, receive(t, q, 1)...)
}

// Several goroutines publish and receive. Every message has to be acknowledged once, no matter how often it was released.
func testConcurrent(t *testing.T, q pipe.Queue) {
	const publishers, receivers, each = 4, 4, 250
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	var wg sync.WaitGroup
	for i := range publishers {
		wg.Go(func() {
			for part := range slices.Chunk(numbered(i*each, each), 10) {
				if err := q.Publish(ctx, part...); err != nil {
					t.Errorf("publish: %v", err)
				}
			}
		})
	}
	var mu sync.Mutex
	done := make(map[string]int)
	for range receivers {
		wg.Go(func() {
			err := q.Receive(ctx, func(d delivery) bool {
				if rand.IntN(4) == 0 {
					if err := d.Release(ctx, pipe.Redelivery{}); err != nil {
						t.Errorf("release: %v", err)
					}
					return true
				}
				if err := d.Ack(ctx); err != nil {
					t.Errorf("ack: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				done[d.ID]++
				if len(done) == publishers*each {
					cancel()
				}
				return true
			})
			if err != nil && !errors.Is(err, ctx.Err()) {
				t.Errorf("receive: %v", err)
			}
		})
	}
	wg.Wait()
	if len(done) != publishers*each {
		t.Errorf("got %d messages, want %d", len(done), publishers*each)
	}
	for id, n := range done {
		if n != 1 {
			t.Errorf("%s was acknowledged %d times", id, n)
		}
	}
	empty(t, q)
}

// A pipeline is stopped and fails again and again, and has to store everything in the end.
func testPipeline(t *testing.T, q pipe.Queue) {
	const items = 500
	publish(t, q, numbered(0, items)...)
	errStep := errors.New("step has failed")

	var mu sync.Mutex
	stored := make(map[string]bool)
	deadline := time.Now().Add(patience)
	for run := 0; ; run++ {
		var opt []glow.NetworkOpt
		if run%3 == 0 {
			opt = append(opt, glow.StopGracetime(patience))
		}
		p := pipe.New(opt...)
		calls := 0
		messages := pipe.Consume(p, q, pipe.MaxInFlight(50)).Map(func(_ context.Context, m pipe.Message, emit pipe.Emit[string]) error {
			calls++
			if calls == 100 {
				switch run % 3 {
				case 0, 1:
					go func() { _ = p.Stop() }()
				default:
					return errStep
				}
			}
			emit(m.ID)
			return nil
		}, pipe.Key("ids"))
		pipe.TryCapture(pipe.Batch(messages, 7, 5*time.Millisecond), func(_ context.Context, ids []string) error {
			if rand.IntN(5) == 0 {
				return errors.New("try again later")
			}
			mu.Lock()
			defer mu.Unlock()
			for _, id := range ids {
				stored[id] = true
			}
			if len(stored) == items {
				go func() { _ = p.Stop() }()
			}
			return nil
		}, pipe.Replicas(3)).Redeliver(nil)

		if err := p.Run(context.Background()); err != nil && !errors.Is(err, errStep) {
			t.Fatal(err)
		}
		mu.Lock()
		n := len(stored)
		mu.Unlock()
		if n == items {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d items are lost", items-n, items)
		}
	}
	// What is left was stored, but not acknowledged before the end of the last run
	for _, d := range receiveFor(t, q, items, quiet) {
		if !stored[d.ID] {
			t.Errorf("%s is unknown", d.ID)
		}
		ack(t, d)
	}
	empty(t, q)
}
