package diskqueue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
)

type delivery = pipe.Delivery[pipe.Message]

// drain acknowledges everything that is in the queue, and returns the IDs.
func drain(t *testing.T, q *Queue) map[string]int {
	t.Helper()
	got := make(map[string]int)
	if q.Len() == 0 {
		return got
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := q.Receive(ctx, func(d delivery) bool {
		got[d.ID]++
		if err := d.Ack(ctx); err != nil {
			t.Errorf("ack: %v", err)
		}
		if q.Len() == 0 {
			cancel()
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := q.Len(); n > 0 {
		t.Fatalf("%d messages are not delivered", n)
	}
	return got
}

// TestRandomCrash uses a queue in random ways, ends it at a random operation of the file system, and opens what is left.
//
//	go test ./pipe/diskqueue -run TestRandomCrash/seed=42/
func TestRandomCrash(t *testing.T) {
	seeds := 1000
	if testing.Short() {
		seeds = 300
	}
	for _, power := range []bool{false, true} {
		t.Run(fmt.Sprintf("power=%v", power), func(t *testing.T) {
			for seed := range seeds {
				t.Run(fmt.Sprintf("seed=%d/", seed), func(t *testing.T) {
					t.Parallel()
					testRandomCrash(t, uint64(seed), power)
				})
			}
		})
	}
}

func FuzzRandomCrash(f *testing.F) {
	f.Add(uint64(1), true)
	f.Fuzz(testRandomCrash)
}

func testRandomCrash(t *testing.T, seed uint64, power bool) {
	rnd := rand.New(rand.NewPCG(seed, 1))
	var mu sync.Mutex
	stored := make(map[string]bool) // Publish has returned
	tried := make(map[string]bool)  // Publish was called
	acking := make(map[string]bool) // Ack was called
	acked := make(map[string]bool)  // Ack has returned
	next := 0

	fs := newFakeFS()
	for round := range 4 {
		var left *fakeFS
		var mustHave, mustNot map[string]bool
		fs.atOp = 1 + rnd.IntN(400)
		fs.onCrash = func() {
			if power {
				left = fs.afterPowerLoss(rnd)
			} else {
				left = fs.afterKill()
			}
			mu.Lock()
			defer mu.Unlock()
			mustHave, mustNot = make(map[string]bool), maps.Clone(acked)
			for id := range stored {
				if !acking[id] {
					mustHave[id] = true
				}
			}
		}
		opts := []Option{func(q *Queue) { q.segmentSize = int64(200 + rnd.IntN(2000)) }}
		if rnd.IntN(2) == 0 {
			opts = append(opts, MaxBytes(int64(3000+rnd.IntN(5000))))
		}
		full := rnd.IntN(3) == 0 // then acknowledgements may not be written down
		if full {
			fs.space = 1000 + rnd.IntN(8000)
		}
		q, err := open(fs, opts...)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}

		// One goroutine publishes, another one receives
		var wg sync.WaitGroup
		ctx, cancel := context.WithCancel(context.Background())
		sizes := rand.New(rand.NewPCG(seed, uint64(10+round)))
		wg.Go(func() {
			defer cancel()
			for range 30 {
				var group []pipe.Message
				mu.Lock()
				for range 1 + sizes.IntN(5) {
					next++
					id := fmt.Sprintf("m%d", next)
					tried[id] = true
					group = append(group, pipe.Message{ID: id, Body: []byte(strings.Repeat(id, sizes.IntN(60)))})
				}
				mu.Unlock()
				err := q.Publish(context.Background(), group...)
				if err != nil && !errors.Is(err, pipe.ErrQueueFull) {
					t.Errorf("publish: %v", err)
				}
				if err == nil {
					mu.Lock()
					for _, m := range group {
						stored[m.ID] = true
					}
					mu.Unlock()
				}
			}
		})
		choices := rand.New(rand.NewPCG(seed, uint64(20+round)))
		var kept []delivery
		wg.Go(func() {
			err := q.Receive(ctx, func(d delivery) bool {
				if want := strings.Repeat(d.ID, len(d.Item.Body)/len(d.ID)); string(d.Item.Body) != want {
					t.Errorf("%s has the wrong body", d.ID)
				}
				if choices.IntN(20) == 0 {
					kept = append(kept, d)
				}
				switch choices.IntN(5) {
				case 0:
					_ = d.Release(ctx, pipe.Redelivery{Uncounted: choices.IntN(2) == 0})
				default:
					if len(kept) > 0 && kept[len(kept)-1].ID == d.ID {
						return true // stays in progress
					}
					mu.Lock()
					acking[d.ID] = true
					mu.Unlock()
					_ = d.Ack(ctx)
					mu.Lock()
					acked[d.ID] = true
					mu.Unlock()
				}
				return true
			})
			if err != nil {
				t.Errorf("receive: %v", err)
			}
		})
		wg.Wait()
		if err := q.Close(); err != nil && !(full && errors.Is(err, syscall.ENOSPC)) {
			t.Errorf("close: %v", err)
		}
		if left == nil {
			// It ended before that
			fs.mu.Lock()
			fs.onCrash()
			fs.mu.Unlock()
		}

		fs = left
		for range rnd.IntN(3) {
			// The process ends again before it gets to do anything
			if q, err = open(fs); err != nil {
				t.Fatalf("round %d: open after the crash: %v", round, err)
			}
			if err := q.Close(); err != nil {
				t.Error(err)
			}
		}
		q, err = open(fs)
		if err != nil {
			t.Fatalf("round %d: open after the crash: %v", round, err)
		}
		got := drain(t, q)
		if err := q.Close(); err != nil {
			t.Error(err)
		}
		for id, n := range got {
			switch {
			case !tried[id]:
				t.Errorf("round %d: %s was never published", round, id)
			case n > 1:
				t.Errorf("round %d: %s is there %d times", round, id, n)
			case mustNot[id] && !power && !full:
				t.Errorf("round %d: %s was acknowledged, but is still there", round, id)
			}
		}
		var lost []string
		for id := range mustHave {
			if got[id] == 0 {
				lost = append(lost, id)
			}
		}
		if len(lost) > 0 {
			slices.Sort(lost)
			t.Fatalf("round %d: %v are lost", round, lost)
		}
		// What was stored after the crash is not there
		clear(stored)
		clear(acking)
		clear(acked)
	}
}
