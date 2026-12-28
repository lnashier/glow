// Package limitertest tests implementations of [pipe.Limiter].
//
//	func TestLimiter(t *testing.T) {
//		const n, per = 20, 200*time.Millisecond
//		limitertest.Run(t, n, per, func(t *testing.T) func() pipe.Limiter {
//			name := t.Name() // each test needs a new limit
//			return func() pipe.Limiter { return newLimiter(name, n, per) }
//		})
//	}
package limitertest

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
)

const patience = 20 * time.Second

// Run runs all tests with limiters that allow n calls in any period of the given length. Choose a small number and a period of at
// least 100 milliseconds, so that the tests are fast and the time a request takes doesn't matter.
//
// n is the most that your limiter allows in the worst case. A token bucket with 20 tokens that is refilled in one period allows
// 40 calls: 20 at once, and 20 more while it is refilled.
//
// open starts a new limit for each test, and returns a function that connects to it. That function is called once for each
// simulated process.
func Run(t *testing.T, n int, per time.Duration, open func(t *testing.T) (connect func() pipe.Limiter)) {
	t.Run("Limit", func(t *testing.T) { testLimit(t, n, per, open(t)) })
	t.Run("ContextDone", func(t *testing.T) { testContextDone(t, open(t)) })
	t.Run("ContextIsDoneAlready", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := open(t)().Wait(ctx); err == nil {
			t.Error("got no error, although the context is done")
		}
	})
}

// testLimit lets several processes make calls as fast as they can.
func testLimit(t *testing.T, n int, per time.Duration, connect func() pipe.Limiter) {
	const processes, replicas = 3, 4
	calls := max(4*n, processes*replicas)
	ctx, cancel := context.WithTimeout(context.Background(), patience+4*per)
	defer cancel()

	var mu sync.Mutex
	var times []time.Time
	left := calls
	var wg sync.WaitGroup
	for range processes {
		l := connect()
		for range replicas {
			wg.Go(func() {
				for {
					mu.Lock()
					if left == 0 {
						mu.Unlock()
						return
					}
					left--
					mu.Unlock()
					if err := l.Wait(ctx); err != nil {
						t.Errorf("wait: %v", err)
						return
					}
					mu.Lock()
					times = append(times, time.Now())
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	Check(t, times, n, per)
}

// Check fails the test if there are more than n calls in any period. It allows for some delay between the limiter and the call.
func Check(t *testing.T, times []time.Time, n int, per time.Duration) {
	t.Helper()
	times = slices.SortedFunc(slices.Values(times), time.Time.Compare)
	tolerance := per / 5
	for i := n; i < len(times); i++ {
		if d := times[i].Sub(times[i-n]); d < per-tolerance {
			t.Errorf("%d calls within %s, the limit is %d within %s", n+1, d, n, per)
			return
		}
	}
}

// testContextDone checks that a call that has to wait returns when its context is done.
func testContextDone(t *testing.T, connect func() pipe.Limiter) {
	l := connect()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error)
	go func() {
		// Sooner or later, it has to wait
		for {
			if err := l.Wait(ctx); err != nil {
				done <- err
				return
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(patience):
		t.Fatal("Wait doesn't return after its context is done")
	}
}
