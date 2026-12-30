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

// enough is how long a process may take to join and to get its first message.
const enough = 5 * time.Second

// receiveSome accepts up to n messages. It is fine if the queue has fewer for this process now, but there must be one.
func receiveSome(t *testing.T, q pipe.Queue, n int) []delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), enough)
	defer cancel()
	var got []delivery
	var more *time.Timer
	err := q.Receive(ctx, func(d delivery) bool {
		if ctx.Err() != nil {
			return false
		}
		if got = append(got, d); len(got) == n {
			cancel()
		}
		if more == nil {
			more = time.AfterFunc(time.Second, cancel)
		}
		return true
	})
	if err != nil && !errors.Is(err, ctx.Err()) {
		t.Fatalf("receive: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("got no message")
	}
	return got
}

// RunKeyed tests a [pipe.KeyedQueue], in addition to [Run]. open makes a new, empty queue for each test, and returns a function
// that connects to it. Each connection stands for another process, so a key must be with only one of them at a time:
//
//	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
//		name := newEmptyQueue(t)
//		return func() pipe.KeyedQueue { return connect(name) }
//	})
//
// The tests accept queues that deliver only one message of a key at a time, queues that keep a key with a process that has nothing to
// do, and queues that give each process a part of the messages, such as the partitions of a log. There must be more than one part
// then, better six or so. Messages in progress must stay hidden for at least a few seconds.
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

	got := receiveSome(t, a, 2)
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

	got := receiveSome(t, a, 4) // it is fine if the queue delivers only one of them at a time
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
//
// Some queues take seconds to let a process join. So the processes live longer if none of them gets a message, and also if all messages
// were done before any key could move, as nothing was tested then.
func testComeAndGo(t *testing.T, connect func() pipe.KeyedQueue) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*patience)
	defer cancel()
	life := 200 * time.Millisecond
	for round := range 4 {
		moves := 0
		if moves, life = comeAndGo(t, ctx, connect, round*1000, life); moves > 0 || t.Failed() {
			return
		}
		life *= 3
	}
	t.Error("no key has moved to another process, although the first one had stopped")
}

// comeAndGo returns how often a key has moved, and how long processes live in the end. That is random, between a tenth of the time life
// and a little more than all of it.
func comeAndGo(t *testing.T, ctx context.Context, connect func() pipe.KeyedQueue, from int, life time.Duration) (int, time.Duration) {
	t.Helper()
	const processes, keys, messages = 4, 10, 400
	all := numbered(from, messages)
	for i := range all {
		all[i].Key = fmt.Sprintf("key%d", i%keys)
	}
	q := connect()
	for part := range slices.Chunk(all, 100) {
		publish(t, q, part...)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type holder struct{ process, messages int }
	var mu sync.Mutex
	holders := make(map[string]*holder)
	done := make(map[string]bool)
	next, moves, received := 0, 0, 0
	longer := life
	last := make(map[string]int)

	process := func(id int) {
		q := connect()
		mu.Lock()
		before, life := received, longer
		mu.Unlock()
		receiveCtx, stop := context.WithTimeout(ctx, life/10+rand.N(life))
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
			received++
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
				time.Sleep(rand.N(life / 2)) // so that there is work for several lives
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
		mu.Lock()
		defer mu.Unlock()
		if received == before {
			longer = min(longer*3/2, patience/2)
		}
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
	return moves, longer
}

// Messages without a key don't wait for each other. While one process has one of them in progress, and asks for no more, another
// process gets others.
//
// The first process can also own a part of the queue, and with it messages of all kinds. If the other one gets nothing at all, that is
// the reason. If it gets only messages with a key, the queue treats the empty key like any other.
func testNoKey(t *testing.T, connect func() pipe.KeyedQueue) {
	const messages = 40
	a, b := connect(), connect()
	publish(t, a, numbered(0, 1)...)
	first := receive(t, a, 1)[0]
	for i, m := range numbered(1, messages) {
		if i%2 == 0 {
			m.Key = fmt.Sprintf("key%d", i)
		}
		publish(t, a, m) // one by one, as a queue may keep the ones of a call together
	}

	ctx, cancel := context.WithTimeout(context.Background(), enough)
	defer cancel()
	var got []delivery
	without := 0
	err := b.Receive(ctx, func(d delivery) bool {
		if ctx.Err() != nil {
			return false
		}
		if d.ID == first.ID {
			t.Errorf("%s was delivered twice at the same time", d.ID)
		}
		if got = append(got, d); d.Item.Key == "" {
			without++
			cancel()
		}
		return true
	})
	if err != nil && !errors.Is(err, ctx.Err()) {
		t.Fatalf("receive: %v", err)
	}
	switch {
	case len(got) == 0:
		t.Log("the first process has kept all the messages, which is fine if it owns a part of the queue")
	case without == 0:
		t.Errorf("a process has got %d messages with a key, but none without one while %s is in progress in another process", len(got), first.ID)
	}
	ack(t, append(got, first)...)
	drain(t, []pipe.KeyedQueue{a, b}, messages-len(got))
}
