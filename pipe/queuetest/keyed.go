package queuetest

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
)

// RunKeyed tests a [pipe.KeyedQueue], in addition to [Run]. open makes a new, empty queue for each test, and returns a function
// that connects to it. Each connection stands for another process, so a key must be with only one of them at a time:
//
//	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
//		name := newEmptyQueue(t)
//		return func() pipe.KeyedQueue { return connect(name) }
//	})
//
// The tests accept queues that deliver only one message of a key at a time, and queues that keep a key with a process that has
// nothing to do. Messages in progress must stay hidden for at least a few seconds.
func RunKeyed(t *testing.T, open func(t *testing.T) (connect func() pipe.KeyedQueue)) {
	for _, tc := range []struct {
		name string
		test func(*testing.T, func() pipe.KeyedQueue)
	}{
		{"KeepsKeys", testKeepsKeys},
		{"OneProcess", testOneProcess},
		{"ReleasedFirst", testReleasedFirst},
		{"ProcessesComeAndGo", testComeAndGo},
		{"NoKey", testNoKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.test(t, open(t))
		})
	}
}

func testKeepsKeys(t *testing.T, connect func() pipe.KeyedQueue) {
	if !connect().KeepsKeys() {
		t.Error("KeepsKeys returns false")
	}
}

// The key stays with a process until all its messages are settled, even if that process doesn't receive anymore.
func testOneProcess(t *testing.T, connect func() pipe.KeyedQueue) {
	a, b := connect(), connect()
	all := numbered(0, 6)
	for i := range all {
		all[i].Key = "key"
	}
	publish(t, a, all...)

	got := receiveFor(t, a, 2, time.Second)
	if len(got) == 0 {
		t.Fatal("got no message")
	}
	for i, d := range got {
		if other := receiveFor(t, b, 1, quiet); len(other) > 0 {
			t.Fatalf("%s was delivered while %s with the same key was in progress in another process", other[0].ID, d.ID)
		}
		if i%2 == 0 {
			ack(t, d)
		} else {
			release(t, pipe.Redelivery{}, d)
		}
	}
	drain(t, []pipe.KeyedQueue{a, b}, len(all)-(len(got)+1)/2)
}

// A process gives messages back in the order it got them, while it still works on others with the same key. Many queues deliver the
// oldest message of a key again at once then, and a process that works on the key would not be the only one anymore.
func testReleasedFirst(t *testing.T, connect func() pipe.KeyedQueue) {
	a, b := connect(), connect()
	all := numbered(0, 5)
	for i := range all {
		all[i].Key = "key"
	}
	publish(t, a, all...)

	got := receiveFor(t, a, 4, time.Second) // it is fine if the queue delivers only one of them at a time
	if len(got) == 0 {
		t.Fatal("got no message")
	}
	for i, d := range got[:len(got)-1] {
		release(t, pipe.Redelivery{}, d)
		if other := receiveFor(t, b, 1, quiet); len(other) > 0 {
			t.Fatalf("%s was delivered to another process after its release, while %s with the same key was still in progress in the first one",
				other[0].ID, got[i+1].ID)
		}
	}
	ack(t, got[len(got)-1])
	drain(t, []pipe.KeyedQueue{a, b}, len(all)-1)
}

// drain acknowledges n messages that any of the processes gets.
func drain(t *testing.T, queues []pipe.KeyedQueue, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, q := range queues {
		wg.Go(func() {
			err := q.Receive(ctx, func(d delivery) bool {
				if err := d.Ack(context.Background()); err != nil {
					t.Errorf("ack: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				if n--; n == 0 {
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
	if n > 0 {
		t.Errorf("%d messages are lost", n)
	}
}

// Processes receive for a while, finish what they have, and are replaced by others. No key may be in two of them.
func testComeAndGo(t *testing.T, connect func() pipe.KeyedQueue) {
	const processes, keys, messages = 4, 10, 1000
	all := numbered(0, messages)
	for i := range all {
		all[i].Key = fmt.Sprintf("key%d", i%keys)
	}
	q := connect()
	for part := range slices.Chunk(all, 100) {
		publish(t, q, part...)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*patience)
	defer cancel()
	type holder struct{ process, messages int }
	var mu sync.Mutex
	holders := make(map[string]*holder)
	done := make(map[string]bool)
	next, moves := 0, 0
	last := make(map[string]int)

	process := func(id int) {
		q := connect()
		receiveCtx, stop := context.WithTimeout(ctx, time.Duration(20+rand.IntN(200))*time.Millisecond)
		defer stop()
		slots := make(chan struct{}, 20)
		var wg sync.WaitGroup
		err := q.Receive(receiveCtx, func(d delivery) bool {
			select {
			case slots <- struct{}{}:
			case <-receiveCtx.Done():
				return false
			}
			key := d.Item.Key
			mu.Lock()
			h := holders[key]
			if h == nil {
				h = &holder{process: id}
				holders[key] = h
				if from, ok := last[key]; ok && from != id {
					moves++
				}
				last[key] = id
			}
			if h.process != id {
				t.Errorf("%s was delivered to process %d while process %d had %d messages with the same key", d.ID, id, h.process, h.messages)
				h.process = id
			}
			h.messages++
			mu.Unlock()

			wg.Go(func() {
				defer func() { <-slots }()
				time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
				again := rand.IntN(5) == 0
				mu.Lock()
				if h.messages--; h.messages == 0 && holders[key] == h {
					delete(holders, key) // it can move as soon as the message is settled
				}
				mu.Unlock()
				if again {
					if err := d.Release(context.Background(), pipe.Redelivery{}); err != nil {
						t.Errorf("release: %v", err)
					}
					return
				}
				if err := d.Ack(context.Background()); err != nil {
					t.Errorf("ack: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				if done[d.ID] {
					t.Errorf("%s was acknowledged twice", d.ID)
				}
				done[d.ID] = true
				if len(done) == messages {
					cancel()
				}
			})
			return true
		})
		if err != nil && receiveCtx.Err() == nil {
			t.Errorf("receive: %v", err)
		}
		wg.Wait()
	}
	var wg sync.WaitGroup
	for range processes {
		wg.Go(func() {
			for ctx.Err() == nil && !t.Failed() {
				mu.Lock()
				next++
				id := next
				mu.Unlock()
				process(id)
			}
		})
	}
	wg.Wait()
	if len(done) < messages && !t.Failed() {
		t.Errorf("%d of %d messages are lost", messages-len(done), messages)
	}
	t.Logf("%d processes, keys have moved %d times", next, moves)
}

// Messages without a key don't wait for each other.
func testNoKey(t *testing.T, connect func() pipe.KeyedQueue) {
	a, b := connect(), connect()
	publish(t, a, numbered(0, 1)...)
	first := receive(t, a, 1)
	publish(t, a, numbered(1, 1)...)
	second := receive(t, b, 1)
	if first[0].ID == second[0].ID {
		t.Errorf("%s was delivered twice at the same time", first[0].ID)
	}
	ack(t, first[0], second[0])
}
