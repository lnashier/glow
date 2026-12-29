package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// takenAfter returns the contexts of deliveries that are taken back some time after they were made. The others are never.
func takenAfter(times map[int]time.Duration) func(int) context.Context {
	return func(n int) context.Context {
		d, ok := times[n]
		if !ok {
			return context.Background()
		}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(d, cancel)
		return ctx
	}
}

// nap sleeps, and returns early with an error if ctx is done.
func nap(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func TestLost(t *testing.T) {
	const s = time.Second
	errStep := errors.New("step has failed")
	twice := func(ctx context.Context, n int, emit pipe.Emit[int]) error {
		emit(n)
		if err := nap(ctx, 10*s); err != nil {
			return err
		}
		emit(n)
		return nil
	}
	never := func(t *testing.T, what string) func(context.Context, pipe.Failed[int]) error {
		return func(_ context.Context, f pipe.Failed[int]) error {
			t.Errorf("%s: %d has failed: %v", what, f.Item, f.Err)
			return nil
		}
	}

	for name, tc := range map[string]struct {
		n     int
		taken map[int]time.Duration
		build func(t *testing.T, p *pipe.Pipeline, in pipe.Stream[int], see func(int))
		seen  []int // by the last step
		want  []string
		lost  int
		took  time.Duration
	}{
		"while it waits for a step": {
			n: 3, taken: map[int]time.Duration{2: 5 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Capture(func(ctx context.Context, n int) error {
					see(n)
					return nap(ctx, 10*s)
				}, pipe.Buffer(3))
			},
			seen: []int{1, 3},
			want: []string{"ack 1", "release 2 uncounted", "ack 3"}, lost: 1, took: 20 * s,
		},
		"before it is emitted": {
			n: 2, taken: map[int]time.Duration{2: 0},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Capture(func(ctx context.Context, n int) error {
					see(n)
					return nap(ctx, s)
				})
			},
			seen: []int{1},
			want: []string{"ack 1", "release 2 uncounted"}, lost: 1, took: s,
		},
		"in Capture": {
			n: 2, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Capture(func(ctx context.Context, n int) error {
					see(n)
					return nap(ctx, 10*s) // the error must not end the run
				})
			},
			seen: []int{1, 2},
			want: []string{"release 1 uncounted", "ack 2"}, lost: 1, took: 13 * s,
		},
		"in Map, after it has emitted something": {
			n: 2, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Map(twice).Capture(func(_ context.Context, n int) error { see(n); return nil })
			},
			seen: []int{1, 2, 2},
			want: []string{"release 1 uncounted", "ack 2"}, lost: 1, took: 13 * s,
		},
		"in Map, which doesn't look at its context": {
			n: 1, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
					time.Sleep(10 * s)
					emit(n)
					return nil
				}).Capture(func(_ context.Context, n int) error { see(n); return nil })
			},
			want: []string{"release 1 uncounted"}, lost: 1, took: 10 * s,
		},
		"in Map, which fails for another reason": {
			n: 1, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Map(func(context.Context, int, pipe.Emit[int]) error {
					time.Sleep(10 * s)
					return errStep
				}).Capture(func(_ context.Context, n int) error { see(n); return nil })
			},
			want: []string{"release 1 uncounted"}, lost: 1, took: 10 * s,
		},
		"in TryMap and TryCapture": {
			n: 4, taken: map[int]time.Duration{1: 3 * s, 4: 15 * s},
			build: func(t *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				odd := in.Filter(func(n int) bool { return n == 1 })
				even := in.Filter(func(n int) bool { return n == 4 })
				ok, failed := pipe.TryMap(odd, twice)
				failed.Capture(never(t, "TryMap"))
				ok.Capture(func(_ context.Context, n int) error { see(n); return nil })
				pipe.TryCapture(even, func(ctx context.Context, n int) error { return nap(ctx, 100*s) }).Capture(never(t, "TryCapture"))
			},
			want: []string{"release 1 uncounted", "ack 2", "ack 3", "release 4 uncounted"}, lost: 2, took: 15 * s,
		},
		"while it waits for a retry": {
			n: 2, taken: map[int]time.Duration{1: 3 * s},
			build: func(t *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				pipe.TryCapture(in, func(_ context.Context, n int) error {
					see(n)
					if n == 1 {
						return errStep
					}
					return nil
				}, pipe.Retry(3, func(int) time.Duration { return time.Hour })).Capture(never(t, "TryCapture"))
			},
			seen: []int{1, 2},
			want: []string{"release 1 uncounted", "ack 2"}, lost: 1, took: 3 * s,
		},
		"while it waits for Rate": {
			n: 3, taken: map[int]time.Duration{2: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Capture(func(_ context.Context, n int) error { see(n); return nil }, pipe.Rate(1, time.Minute))
			},
			seen: []int{1, 3},
			want: []string{"ack 1", "release 2 uncounted", "ack 3"}, lost: 1, took: time.Minute,
		},
		"while it waits for a limiter": {
			n: 2, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				first := true
				in.Capture(func(_ context.Context, n int) error { see(n); return nil }, pipe.RateLimiter(limiterFunc(func(ctx context.Context) error {
					if first {
						first = false
						return nap(ctx, time.Hour)
					}
					return nil
				})))
			},
			seen: []int{2},
			want: []string{"release 1 uncounted", "ack 2"}, lost: 1, took: 3 * s,
		},
		"in several branches": {
			n: 1, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Capture(func(_ context.Context, n int) error { see(n); return nil }) // done in time
				in.Capture(func(ctx context.Context, _ int) error { return nap(ctx, 100*s) })
				in.Capture(func(context.Context, int) error { time.Sleep(20 * s); return nil }) // the last one
			},
			seen: []int{1},
			want: []string{"release 1 uncounted"}, lost: 1, took: 20 * s,
		},
		"on its way to Redeliver": {
			n: 1, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], _ func(int)) {
				in.Map(func(ctx context.Context, n int, emit pipe.Emit[int]) error {
					time.Sleep(5 * s)
					emit(n)
					return nil
				}).Redeliver(pipe.Exponential(time.Minute, time.Minute))
			},
			want: []string{"release 1 uncounted"}, lost: 1, took: 5 * s,
		},
		"in an open batch": {
			n: 4, taken: map[int]time.Duration{2: 3 * s, 4: 3 * s},
			build: func(t *testing.T, p *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				// Items from Read are never taken back
				more := pipe.Read(p, func(ctx context.Context, emit pipe.Emit[int]) error {
					time.Sleep(s)
					emit(5)
					return nap(ctx, 20*s)
				})
				pipe.Batch(pipe.Merge(more, in.Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
					if n == 4 {
						time.Sleep(2 * s) // after the one from Read
					}
					emit(n)
					return nil
				})), 100, 10*s).Capture(func(_ context.Context, all []int) error {
					if want := []int{1, 3, 5}; !slices.Equal(all, want) {
						t.Errorf("got the batch %v, want %v", all, want)
					}
					see(len(all))
					return nil
				})
			},
			seen: []int{3},
			want: []string{"ack 1", "release 2 uncounted", "ack 3", "release 4 uncounted"}, lost: 2, took: 21 * s,
		},
		"before it gets into a batch": {
			n: 3, taken: map[int]time.Duration{2: s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				slow := in.Peek(func(int) { time.Sleep(2 * s) }) // so that 2 is lost before the step for batches gets it
				again := pipe.Batch(slow, 1, time.Minute).Map(func(_ context.Context, all []int, emit pipe.Emit[int]) error {
					emit(all[0])
					return nil
				})
				pipe.Batch(again, 2, time.Minute).Capture(func(_ context.Context, all []int) error {
					for _, n := range all {
						see(n)
					}
					return nil
				})
			},
			seen: []int{1, 3},
			want: []string{"ack 1", "release 2 uncounted", "ack 3"}, lost: 1, took: 4 * s,
		},
		"as the only one in a batch": {
			n: 1, taken: map[int]time.Duration{1: 3 * s},
			build: func(t *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				open := in.Map(func(ctx context.Context, n int, emit pipe.Emit[int]) error {
					emit(n)
					time.Sleep(5 * s) // keeps the batch open
					return nil
				})
				pipe.Batch(open, 10, time.Minute).Capture(func(_ context.Context, all []int) error {
					t.Errorf("got the batch %v", all)
					return nil
				})
			},
			want: []string{"release 1 uncounted"}, lost: 1, took: 5 * s,
		},
		"in a batch that was sent": {
			n: 4, taken: map[int]time.Duration{1: 3 * s, 3: 3 * s, 4: 14 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				pipe.Batch(in, 2, time.Minute).Capture(func(ctx context.Context, all []int) error {
					err := nap(ctx, 10*s)
					if err == nil {
						see(all[0])
					}
					return err
				})
			},
			// 2 is still ours, so the first batch goes on
			seen: []int{1},
			want: []string{"ack 1", "ack 2", "release 3 uncounted", "release 4 uncounted"}, lost: 2, took: 14 * s,
		},
		"in a batch of batches": {
			n: 4, taken: map[int]time.Duration{1: 3 * s, 2: 4 * s, 3: 5 * s, 4: 6 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], _ func(int)) {
				pipe.Batch(pipe.Batch(in, 2, time.Minute), 2, time.Minute).Capture(func(ctx context.Context, _ [][]int) error {
					return nap(ctx, time.Hour)
				})
			},
			want: []string{"release 1 uncounted", "release 2 uncounted", "release 3 uncounted", "release 4 uncounted"}, lost: 4, took: 6 * s,
		},
		"before Through publishes it": {
			n: 3, taken: map[int]time.Duration{1: 2 * s, 3: 2 * s},
			build: func(_ *testing.T, p *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				q := &hooked{Queue: memqueue.New(), publish: func(context.Context, []pipe.Message) error {
					time.Sleep(5 * s)
					return nil
				}}
				// 1 is being published when it is lost, so it is stored
				ok, bad := pipe.Through(in, q, pipe.JSON[int]())
				bad.Capture(ignore)
				ok.Capture(stopAfter(p, 2, func(_ context.Context, n int) { see(n) }))
			},
			seen: []int{1, 2},
			want: []string{"ack 1", "ack 2", "release 3 uncounted"}, lost: 1, took: 10 * s,
		},
		"before Through publishes it again": {
			n: 3, taken: map[int]time.Duration{2: 30 * s},
			build: func(_ *testing.T, p *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				q := answer(func(_ int, m pipe.Message) error {
					if m.ID == "m2" {
						return errStep
					}
					return nil
				})
				ok, bad := pipe.Through(in, q, pipe.JSON[int](), pipe.Retry(1, func(int) time.Duration { return time.Minute }))
				bad.Capture(ignore)
				ok.Capture(func(_ context.Context, n int) error { see(n); return nil })
				time.AfterFunc(100*s, func() { _ = p.Stop() })
			},
			seen: []int{1, 3},
			want: []string{"ack 1", "release 2 uncounted", "ack 3"}, lost: 1, took: 100 * s,
		},
		"after everything was done": {
			n: 1, taken: map[int]time.Duration{1: 3 * s},
			build: func(_ *testing.T, _ *pipe.Pipeline, in pipe.Stream[int], see func(int)) {
				in.Capture(func(_ context.Context, n int) error { see(n); time.Sleep(2 * s); return nil })
			},
			seen: []int{1},
			want: []string{"ack 1"}, took: 2 * s,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &mail{n: tc.n, attempt: 1, context: takenAfter(tc.taken)}
				p := withGrace()
				var mu sync.Mutex
				var seen []int
				tc.build(t, p, pipe.Consume(p, source, pipe.Key("in")), func(n int) {
					mu.Lock()
					defer mu.Unlock()
					seen = append(seen, n)
				})
				begin := time.Now()
				if err := p.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(begin); took != tc.took {
					t.Errorf("took %s, want %s", took, tc.took)
				}
				slices.Sort(seen)
				if !slices.Equal(seen, tc.seen) {
					t.Errorf("the last step has got %v, want %v", seen, tc.seen)
				}
				source.check(t, tc.want...)
				if stats := p.Stats()[0]; stats.Lost != tc.lost || stats.AckFailed != 0 || stats.InFlight != 0 {
					t.Errorf("got %+v, want %d lost", stats, tc.lost)
				}
				for _, stats := range p.Stats() {
					if stats.Failed != 0 {
						t.Errorf("got %+v", stats)
					}
				}
			})
		})
	}
}

// A lost item must not take the place of another one.
func TestLostMakesRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &mail{n: 5, context: takenAfter(map[int]time.Duration{1: time.Second, 2: time.Second})}
		p := pipe.New()
		pipe.Consume(p, source, pipe.MaxInFlight(2)).Capture(func(ctx context.Context, n int) error {
			if n <= 2 {
				return nap(ctx, time.Hour)
			}
			return nil
		}, pipe.Replicas(2))
		begin := time.Now()
		mustRun(t, p)
		if took := time.Since(begin); took != time.Second {
			t.Errorf("took %s", took)
		}
	})
}

// Ack and Release may fail for an item that was taken back. Other failures still count, even if the source uses the context to
// clean up.
func TestLostSettleFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		contexts := takenAfter(map[int]time.Duration{1: time.Second})
		cleanup := make(map[int]context.CancelFunc)
		source := &mail{n: 2, context: func(n int) context.Context {
			ctx, cancel := context.WithCancel(contexts(n))
			cleanup[n] = cancel
			return ctx
		}}
		source.settling = func(context.Context) error {
			time.Sleep(time.Second) // both calls have begun
			for _, cancel := range cleanup {
				cancel()
			}
			return errors.New("no such message")
		}
		p := pipe.New()
		pipe.Batch(pipe.Consume(p, source), 2, time.Second).Capture(func(context.Context, []int) error {
			time.Sleep(5 * time.Second)
			return nil
		})
		mustRun(t, p)
		source.check(t, "ack 1", "ack 2")
		if s := p.Stats()[0]; s.Lost != 1 || s.AckFailed != 1 {
			t.Errorf("got %+v", s)
		}
	})
}

// The run ends while a function is working on a lost item.
func TestLostWhenRunEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		opt []glow.NetworkOpt
		err error
	}{
		"stopped with a grace period": {[]glow.NetworkOpt{glow.StopGracetime(time.Minute)}, nil},
		"stopped":                     {nil, nil},
		"step fails":                  {nil, errRandom},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &mail{n: 3, endless: true, context: takenAfter(map[int]time.Duration{1: 2 * time.Second, 2: 2 * time.Second})}
				p := pipe.New(tc.opt...)
				in := pipe.Consume(p, source)
				in.Capture(func(_ context.Context, n int) error {
					time.Sleep(5 * time.Second) // doesn't look at its context
					if n == 3 {
						return tc.err
					}
					return nil
				}, pipe.Replicas(3))
				if tc.err == nil {
					time.AfterFunc(3*time.Second, func() { _ = p.Stop() })
				}
				if err := p.Run(context.Background()); !errors.Is(err, tc.err) {
					t.Fatal(err)
				}
				if len(source.log) != 3 || !slices.Contains(source.log, "release 1 uncounted") || !slices.Contains(source.log, "release 2 uncounted") {
					t.Errorf("got %v", source.log)
				}
				if s := p.Stats()[0]; s.Lost != 2 {
					t.Errorf("got %+v", s)
				}
			})
		})
	}
}

// taking is a queue that takes messages back now and then, and delivers them again at once, as if there was another process.
type taking struct {
	*memqueue.Queue
	chance int // one of so many

	open    atomic.Int64 // accepted, and not settled yet
	taken   atomic.Int64
	settled atomic.Int64
	twice   atomic.Int64 // settled more than once
}

var errTaken = errors.New("another process has it")

func (q *taking) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	return q.Queue.Receive(ctx, func(d pipe.Delivery[pipe.Message]) bool {
		taken, cancel := context.WithCancel(context.Background())
		var once sync.Once // the queue allows only one of them
		var calls atomic.Int64
		ack, release := d.Ack, d.Release
		settle := func(f func() error) error {
			q.open.Add(-1)
			q.settled.Add(1)
			if calls.Add(1) > 1 {
				q.twice.Add(1)
			}
			err := errTaken
			once.Do(func() { err = f() })
			cancel() // to clean up, as an adapter may do
			return err
		}
		d.Context = taken
		d.Ack = func(ctx context.Context) error { return settle(func() error { return ack(ctx) }) }
		d.Release = func(ctx context.Context, r pipe.Redelivery) error {
			return settle(func() error { return release(ctx, r) })
		}
		q.open.Add(1)
		if !emit(d) {
			q.open.Add(-1)
			cancel()
			return false
		}
		if rand.IntN(q.chance) == 0 {
			time.AfterFunc(time.Duration(rand.IntN(2000))*time.Microsecond, func() {
				once.Do(func() {
					q.taken.Add(1)
					cancel()
					_ = release(context.Background(), pipe.Redelivery{})
				})
			})
		}
		return true
	})
}

// Queues take messages back all the time, answer for each message, and runs end in all kinds of ways. Nothing may be lost, every
// delivery is settled once, and nothing stays in progress.
func TestLostRandom(t *testing.T) {
	const items = 150
	errRun, errBusy := errors.New("run fails"), errors.New("busy")
	for seed := range 40 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			rnd := rand.New(rand.NewPCG(uint64(seed), 0))
			in := &taking{Queue: memqueue.New(), chance: 3 + rnd.IntN(10)}
			mid := &taking{Queue: memqueue.New(memqueue.MaxMessages(5 + rnd.IntN(100))), chance: 3 + rnd.IntN(10)}
			for i := range items {
				if err := in.Publish(ctx, pipe.Message{ID: fmt.Sprint(i), Body: fmt.Append(nil, i)}); err != nil {
					t.Fatal(err)
				}
			}
			wait := func(ctx context.Context) error {
				if rand.IntN(4) > 0 {
					return nil
				}
				if d := time.Duration(rand.IntN(1000)) * time.Microsecond; rand.IntN(2) == 0 {
					return nap(ctx, d)
				} else {
					time.Sleep(d)
				}
				return nil
			}
			var mu sync.Mutex
			stored := make(map[string]int)
			lost := 0
			for in.Len()+mid.Len() > 0 {
				p := pipe.New(glow.StopGracetime(time.Duration(rnd.IntN(2)) * 10 * time.Second))
				numbers, bad := pipe.Decode(pipe.Consume(p, in, pipe.MaxInFlight(5+rnd.IntN(50))), pipe.JSON[int]())
				bad.Redeliver(nil)
				halves := numbers.Map(func(ctx context.Context, n int, emit pipe.Emit[int]) error {
					emit(n)
					err := wait(ctx)
					emit(-n)
					return err
				}, pipe.Key("split"), pipe.Replicas(1+rnd.IntN(3)))
				halves.Filter(func(n int) bool { return n%3 == 0 }).Capture(func(ctx context.Context, _ int) error { return wait(ctx) })
				saved, bad := pipe.Through(halves, partly{mid, errBusy}, pipe.JSON[int](), pipe.Replicas(1+rnd.IntN(3)), pipe.Retry(100, nil))
				bad.Redeliver(nil)
				type half struct {
					id string
					n  int
				}
				named := saved.Map(func(ctx context.Context, n int, emit pipe.Emit[half]) error {
					id, _ := pipe.DeliveryOf(ctx)
					id, _, _ = strings.Cut(id, "/named")
					emit(half{id, n})
					return nil
				}, pipe.Key("named"))
				batches := pipe.BatchBy(named, func(h half) int { return h.n % 5 }, 1+rnd.IntN(10), time.Millisecond)
				pipe.TryCapture(batches, func(ctx context.Context, b pipe.KeyBatch[int, half]) error {
					if err := wait(ctx); err != nil {
						return err
					}
					switch rand.IntN(30) {
					case 0:
						return errors.New("later")
					case 1:
						go func() { _ = p.Stop() }()
					case 2:
						if rand.IntN(3) == 0 {
							return pipe.Permanent(errRun)
						}
					}
					mu.Lock()
					defer mu.Unlock()
					for _, h := range b.Items {
						stored[h.id] = h.n
					}
					return nil
				}, pipe.Replicas(4)).Redeliver(nil)
				timer := time.AfterFunc(200*ms, func() { _ = p.Stop() }) // when nothing is left
				err := p.Run(ctx)
				timer.Stop()
				if err != nil {
					t.Fatalf("%v, %d and %d messages are left", err, in.Len(), mid.Len())
				}
				if a, b := in.open.Load(), mid.open.Load(); a != 0 || b != 0 {
					t.Fatalf("%d and %d deliveries are not settled after the run", a, b)
				}
				for _, s := range p.Stats() {
					lost += s.Lost
					if s.InFlight != 0 {
						t.Errorf("got %+v", s)
					}
				}
			}
			if n := in.twice.Load() + mid.twice.Load(); n > 0 {
				t.Errorf("%d deliveries were settled more than once", n)
			}
			if in.taken.Load() > 0 && lost == 0 {
				t.Error("no item is counted as lost")
			}
			if len(stored) != 2*items {
				t.Errorf("got %d items, want %d", len(stored), 2*items)
			}
			for i := range items {
				if a, b := stored[fmt.Sprintf("%d/split.0", i)], stored[fmt.Sprintf("%d/split.1", i)]; a != i || b != -i {
					t.Errorf("item %d has become %d and %d", i, a, b)
				}
			}
		})
	}
}

// partly is a queue that stores only some of the messages.
type partly struct {
	*taking
	err error
}

func (q partly) Publish(ctx context.Context, messages ...pipe.Message) error {
	errs := make([]error, len(messages))
	for i, m := range messages {
		if errs[i] = q.taking.Publish(ctx, m); errs[i] == nil && rand.IntN(10) == 0 {
			errs[i] = q.err // it is stored anyway
		}
	}
	return pipe.NewPublishError(errs)
}
