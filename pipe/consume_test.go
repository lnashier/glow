package pipe_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// mail is a source of the numbers from 1 to n, and writes down what happens to them.
type mail struct {
	n        int
	attempt  int
	endless  bool                        // wait for the end of the run after the last item
	settling func(context.Context) error // called by Ack and Release
	context  func(n int) context.Context // of each delivery, optional

	mu    sync.Mutex
	log   []string
	calls int
}

func (m *mail) Receive(ctx context.Context, emit func(pipe.Delivery[int]) bool) error {
	settle := func(ctx context.Context, what string) error {
		m.mu.Lock()
		m.log = append(m.log, what)
		m.calls++
		m.mu.Unlock()
		if m.settling != nil {
			return m.settling(ctx)
		}
		return nil
	}
	for i := 1; i <= m.n; i++ {
		var taken context.Context
		if m.context != nil {
			taken = m.context(i)
		}
		if !emit(pipe.Delivery[int]{
			Context: taken,
			Item:    i,
			ID:      fmt.Sprintf("m%d", i),
			Attempt: m.attempt,
			Ack:     func(ctx context.Context) error { return settle(ctx, fmt.Sprintf("ack %d", i)) },
			Release: func(ctx context.Context, r pipe.Redelivery) error {
				what := fmt.Sprintf("release %d", i)
				if r.After > 0 {
					what += " after " + r.After.String()
				}
				if r.Uncounted {
					what += " uncounted"
				}
				return settle(ctx, what)
			},
		}) {
			return nil
		}
	}
	if m.endless {
		<-ctx.Done()
	}
	return nil
}

func (m *mail) check(t *testing.T, want ...string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	got := slices.Sorted(slices.Values(m.log))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("\n got %v\nwant %v", got, want)
	}
}

func same(_ context.Context, n int, emit pipe.Emit[int]) error {
	emit(n)
	return nil
}

func ignore[T any](context.Context, T) error { return nil }

func TestConsume(t *testing.T) {
	errOne := errors.New("one")
	failOne := func(_ context.Context, n int, emit pipe.Emit[int]) error {
		if n == 1 {
			return errOne
		}
		emit(n)
		return nil
	}
	for name, tc := range map[string]struct {
		build func(p *pipe.Pipeline, s pipe.Stream[int])
		want  []string
		err   error
	}{
		"captured": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) { s.Capture(ignore) },
			want:  []string{"ack 1", "ack 2"},
		},
		"counted and collected": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) { s.Count(); s.Collect() },
			want:  []string{"ack 1", "ack 2"},
		},
		"dropped by Filter": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				s.Filter(func(int) bool { return false }).Capture(ignore)
			},
			want: []string{"ack 1", "ack 2"},
		},
		"dropped by Map and TryMap": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				ok, failed := pipe.TryMap(s, func(context.Context, int, pipe.Emit[int]) error { return nil })
				ok.Capture(ignore)
				failed.Redeliver(nil)
				s.Map(func(context.Context, int, pipe.Emit[int]) error { return nil }).Capture(ignore)
			},
			want: []string{"ack 1", "ack 2"},
		},
		"failed items captured": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				ok, failed := pipe.TryMap(s, failOne)
				ok.Capture(ignore)
				failed.Capture(ignore)
			},
			want: []string{"ack 1", "ack 2"},
		},
		"failed items delivered again": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				ok, failed := pipe.TryMap(s, failOne)
				ok.Capture(ignore)
				failed.Redeliver(func(attempt int) time.Duration { return time.Duration(attempt) * time.Second })
				s.Capture(ignore) // doesn't change it
			},
			want: []string{"release 1 after 3s", "ack 2"},
		},
		"delivered again, uncounted": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				s.Redeliver(func(attempt int) time.Duration { return time.Duration(attempt) * time.Second }, pipe.Uncounted())
			},
			want: []string{"release 1 after 3s uncounted", "release 2 after 3s uncounted"},
		},
		"delivered again by two steps, one counts": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				s.Redeliver(nil, pipe.Uncounted())
				s.Redeliver(nil)
			},
			want: []string{"release 1", "release 2"},
		},
		"failed batch delivered again": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				pipe.TryCapture(pipe.Batch(s, 2, time.Second), func(context.Context, []int) error { return errOne }).
					Redeliver(func(int) time.Duration { return time.Minute })
			},
			want: []string{"release 1 after 1m0s", "release 2 after 1m0s"},
		},
		"batch of batches": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				pipe.Batch(pipe.Batch(s, 1, time.Second), 2, time.Second).Capture(ignore)
			},
			want: []string{"ack 1", "ack 2"},
		},
		"Take has enough": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				// The batch makes sure that both items get to Take
				pipe.Batch(s, 2, time.Second).Map(func(_ context.Context, b []int, emit pipe.Emit[int]) error {
					emit(b[0])
					return nil
				}).Capture(ignore)
				s.Take(0).Capture(ignore)
			},
			want: []string{"ack 1", "ack 2"},
		},
		"only Take is left": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				s.Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
					time.Sleep(time.Second) // item 2 is accepted before Take has enough
					emit(n)
					return nil
				}, pipe.Buffer(5)).Take(1).Capture(ignore)
			},
			want: []string{"ack 1", "release 2 uncounted"},
		},
		"only Take is left after TryMap": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				ok, failed := pipe.TryMap(s, same)
				failed.Capture(ignore) // gets nothing, and that is not the end of the work
				ok.Map(slow(time.Second), pipe.Buffer(5)).Take(1).Capture(ignore)
			},
			want: []string{"ack 1", "release 2 uncounted"},
		},
		"merged with Read": {
			build: func(p *pipe.Pipeline, s pipe.Stream[int]) {
				pipe.Batch(pipe.Merge(s, pipe.Read(p, numbers(5))), 3, time.Second).Capture(ignore)
			},
			want: []string{"ack 1", "ack 2"},
		},
		"merged with itself, shared replicas": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				pipe.Merge(s, s).Map(same, pipe.Replicas(3)).Capture(ignore, pipe.Replicas(2))
				s.Capture(ignore, pipe.Replicas(3))
			},
			want: []string{"ack 1", "ack 2"},
		},
		"step fails": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				s.Map(func(ctx context.Context, n int, emit pipe.Emit[int]) error {
					time.Sleep(time.Second)
					return failOne(ctx, n, emit)
				}, pipe.Buffer(5)).Capture(ignore)
			},
			want: []string{"release 1", "release 2 uncounted"},
			err:  errOne,
		},
		"step fails with a batch": {
			build: func(_ *pipe.Pipeline, s pipe.Stream[int]) {
				pipe.Batch(s, 2, time.Second).Capture(func(context.Context, []int) error { return errOne })
			},
			want: []string{"release 1", "release 2"},
			err:  errOne,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := pipe.New()
				source := &mail{n: 2, attempt: 3}
				tc.build(p, pipe.Consume(p, source))
				if err := p.Run(context.Background()); !errors.Is(err, tc.err) {
					t.Fatalf("got %v, want %v", err, tc.err)
				}
				source.check(t, tc.want...)
			})
		})
	}
}

// An item is acknowledged only after the slowest branch is done with it.
func TestConsumeWaitsForAllWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		source := &mail{n: 1}
		s := pipe.Consume(p, source)
		s.Capture(ignore)
		stored := false
		pipe.Batch(s, 10, time.Second).Map(func(_ context.Context, b []int, emit pipe.Emit[int]) error {
			emit(1)
			emit(2)
			return nil
		}).Capture(func(_ context.Context, n int) error {
			time.Sleep(time.Minute)
			source.check(t) // nothing yet
			stored = n == 2
			return nil
		})
		source.settling = func(context.Context) error {
			if !stored {
				t.Error("acknowledged too early")
			}
			return nil
		}
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		source.check(t, "ack 1")
	})
}

func TestConsumeStop(t *testing.T) {
	for name, tc := range map[string]struct {
		grace  time.Duration
		cancel bool
		want   []string
		err    error
	}{
		"sudden":          {want: []string{"ack 1", "release 2 uncounted", "release 3 uncounted"}},
		"context is done": {cancel: true, want: []string{"ack 1", "release 2 uncounted", "release 3 uncounted"}, err: context.Canceled},
		"graceful":        {grace: time.Minute, want: []string{"ack 1", "ack 2", "ack 3"}},
		"grace runs out": {grace: 10 * time.Second, want: []string{"ack 1", "ack 2", "release 3 uncounted"},
			err: glow.ErrGraceExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := pipe.New(glow.StopGracetime(tc.grace))
				source := &mail{n: 3, endless: true, settling: func(ctx context.Context) error { return ctx.Err() }}
				pipe.Consume(p, source).Capture(func(ctx context.Context, _ int) error {
					select {
					case <-time.After(10 * time.Second):
					case <-ctx.Done():
					}
					return nil
				}, pipe.Buffer(5))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				time.AfterFunc(15*time.Second, func() {
					if tc.cancel {
						cancel()
						return
					}
					_ = p.Stop()
				})
				if err := p.Run(ctx); !errors.Is(err, tc.err) {
					t.Fatalf("got %v, want %v", err, tc.err)
				}
				source.check(t, tc.want...)
				for _, s := range p.Stats() {
					if s.AckFailed != 0 {
						t.Errorf("calls had a context that was done: %+v", s)
					}
				}
			})
		})
	}
}

// A source that hangs must not keep Run from returning.
func TestConsumeSettleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		source := &mail{n: 3, settling: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		pipe.Consume(p, source, pipe.Key("consume")).Capture(ignore)
		begin := time.Now()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begin); took != 5*time.Second {
			t.Errorf("took %s, want 5s", took)
		}
		if s := p.Stats()[0]; s.AckFailed != 3 {
			t.Errorf("got %+v, want 3 failed calls", s)
		}
	})
}

func TestAckTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
		// Each source has its own time
		pipe.Consume(p, &mail{n: 1, settling: hang}, pipe.AckTimeout(time.Second), pipe.Key("a")).Capture(ignore)
		pipe.Consume(p, &mail{n: 1, settling: hang}, pipe.AckTimeout(time.Minute), pipe.Key("b")).Capture(ignore)
		begin := time.Now()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begin); took != time.Minute {
			t.Errorf("took %s, want 1m", took)
		}
	})
}

// A database is down for 10 hours. Healthy items must not be set aside, the delay has to grow, and an item that is to blame
// still gets set aside.
func TestUncounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := memqueue.New()
		put(t, queue, pipe.Message{ID: "healthy"}, pipe.Message{ID: "bad"})
		begin := time.Now()
		calls := 0
		var stored, aside []string
		for len(stored)+len(aside) < 2 {
			p := withGrace()
			fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, queue), 10)
			ok, bad := pipe.TryMap(fresh, func(_ context.Context, m pipe.Message, emit pipe.Emit[pipe.Message]) error {
				if m.ID == "bad" {
					return errors.New("bad")
				}
				emit(m)
				return nil
			})
			bad.Redeliver(pipe.Exponential(time.Second, time.Minute))
			pipe.TryCapture(ok, func(_ context.Context, m pipe.Message) error {
				calls++
				if time.Since(begin) < 10*time.Hour {
					return errors.New("database is down")
				}
				stored = append(stored, m.ID)
				return nil
			}).Redeliver(pipe.Exponential(time.Second, time.Hour), pipe.Uncounted())
			exhausted.Capture(func(_ context.Context, f pipe.Failed[pipe.Message]) error {
				aside = append(aside, f.Item.ID)
				return nil
			})
			time.AfterFunc(12*time.Hour, func() { _ = p.Stop() })
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(stored, []string{"healthy"}) || !slices.Equal(aside, []string{"bad"}) {
			t.Errorf("stored %v, set aside %v", stored, aside)
		}
		if calls > 40 {
			t.Errorf("%d calls, so the delay doesn't grow", calls)
		}
	})
}

func TestMaxInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		// Items take no time, and acknowledging them takes a second
		source := &mail{n: 10, settling: func(context.Context) error {
			time.Sleep(time.Second)
			return nil
		}}
		// It is also lower than the batch size, so batches have to wait for their time limit
		pipe.Batch(pipe.Consume(p, source, pipe.MaxInFlight(5)), 100, time.Second).Capture(func(_ context.Context, b []int) error {
			if len(b) != 5 {
				t.Errorf("got a batch of %d, want 5", len(b))
			}
			return nil
		})
		begin := time.Now()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		// The input ends with the second batch, so that one doesn't wait
		if took := time.Since(begin); took != 3*time.Second {
			t.Errorf("took %s, want 3s", took)
		}
	})
}

// The next run starts from zero.
func TestConsumeRunAgain(t *testing.T) {
	p := pipe.New()
	source := &mail{n: 2}
	fail := true
	pipe.Consume(p, source, pipe.MaxInFlight(1)).Capture(func(context.Context, int) error {
		if fail {
			return errors.New("down")
		}
		return nil
	})
	if err := p.Run(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	source.check(t, "release 1")
	source.log, fail = nil, false
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	source.check(t, "ack 1", "ack 2")
}

func TestConsumeErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		build func(p *pipe.Pipeline)
		want  error
	}{
		"Batch without a time limit": {func(p *pipe.Pipeline) {
			pipe.Batch(pipe.Consume(p, &mail{}).Map(same), 10, 0).Capture(ignore)
		}, pipe.ErrBadOption},
		"BatchBy without a time limit": {func(p *pipe.Pipeline) {
			key := func(n int) int { return n }
			pipe.BatchBy(pipe.Consume(p, &mail{}), key, 10, 0).Capture(ignore)
		}, pipe.ErrBadOption},
		"Redeliver after Read": {func(p *pipe.Pipeline) {
			pipe.Merge(pipe.Consume(p, &mail{}), pipe.Read(p, numbers(1))).Redeliver(nil)
		}, pipe.ErrBadOption},
		"Uncounted of another step": {func(p *pipe.Pipeline) {
			pipe.Consume(p, &mail{}).Capture(ignore, pipe.Uncounted())
		}, pipe.ErrBadOption},
		"AckTimeout is zero": {func(p *pipe.Pipeline) {
			pipe.Consume(p, &mail{}, pipe.AckTimeout(0)).Capture(ignore)
		}, pipe.ErrBadOption},
		"AckTimeout of another step": {func(p *pipe.Pipeline) {
			pipe.Read(p, numbers(1), pipe.AckTimeout(time.Second)).Capture(ignore)
		}, pipe.ErrBadOption},
		"Redeliver without Release": {func(p *pipe.Pipeline) {
			source := sourceFunc[int](func(ctx context.Context, emit func(pipe.Delivery[int]) bool) error {
				emit(pipe.Delivery[int]{})
				<-ctx.Done()
				return nil
			})
			ok, failed := pipe.TryMap(pipe.Consume(p, source).Map(same), same)
			ok.Capture(ignore)
			failed.Redeliver(nil)
			pipe.Consume(p, &mail{}).Capture(ignore)
		}, pipe.ErrBadOption},
		"MaxInFlight is zero": {func(p *pipe.Pipeline) {
			pipe.Consume(p, &mail{}, pipe.MaxInFlight(0)).Capture(ignore)
		}, pipe.ErrBadOption},
		"MaxInFlight of another step": {func(p *pipe.Pipeline) {
			pipe.Read(p, numbers(1), pipe.MaxInFlight(1)).Capture(ignore)
		}, pipe.ErrBadOption},
		"no source": {func(p *pipe.Pipeline) {
			pipe.Consume[int](p, nil).Capture(ignore)
		}, pipe.ErrBadOption},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			tc.build(p)
			if err := p.Run(context.Background()); !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestConsumeReceiveFails(t *testing.T) {
	errDown := errors.New("queue is down")
	p := pipe.New()
	pipe.Consume(p, sourceFunc[int](func(context.Context, func(pipe.Delivery[int]) bool) error { return errDown }), pipe.Key("queue")).Capture(ignore)
	err := p.Run(context.Background())
	if node := (*glow.NodeError)(nil); !errors.As(err, &node) || node.Node != "queue" || !errors.Is(err, errDown) {
		t.Errorf("got %v", err)
	}
}

func TestConsumeLateEmit(t *testing.T) {
	for name, result := range map[string]error{"function returned nil": nil, "function failed": errors.New("timeout")} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var wg sync.WaitGroup
				p := pipe.New()
				source := &mail{n: 1, endless: true}
				ok, failed := pipe.TryMap(pipe.Consume(p, source), func(_ context.Context, n int, emit pipe.Emit[int]) error {
					wg.Go(func() {
						time.Sleep(time.Second)
						emit(n)
					})
					return result
				}, pipe.Key("leaky"))
				ok.Capture(ignore)
				failed.Capture(ignore)
				time.AfterFunc(time.Minute, func() { _ = p.Stop() })
				begin := time.Now()
				err := p.Run(context.Background())
				wg.Wait()
				if late := lateOf(t, p, "leaky"); late != 1 {
					t.Errorf("got %d late items, want 1", late)
				}
				if result != nil {
					if err != nil {
						t.Errorf("got %v, want no error", err)
					}
					return
				}
				if node := (*glow.NodeError)(nil); !errors.Is(err, pipe.ErrLateEmit) || !errors.As(err, &node) || node.Node != "leaky" {
					t.Errorf("got %v", err)
				}
				if took := time.Since(begin); took != time.Second {
					t.Errorf("run ended after %s, want 1s", took)
				}
			})
		})
	}
}

// The source keeps an item that it emits too late, so nothing is lost.
func TestConsumeRefusesLateItems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		p := pipe.New()
		pipe.Consume(p, sourceFunc[int](func(_ context.Context, emit func(pipe.Delivery[int]) bool) error {
			wg.Go(func() {
				time.Sleep(time.Second)
				if emit(pipe.Delivery[int]{}) {
					t.Error("late item was accepted")
				}
			})
			return nil
		}), pipe.Key("consume")).Map(slow(time.Minute)).Capture(ignore)
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if late := lateOf(t, p, "consume"); late != 0 {
			t.Errorf("got %d late items, want 0", late)
		}
	})
}

func TestConsumeStepLeaves(t *testing.T) {
	p := pipe.New()
	source := &mail{n: 1, endless: true}
	pipe.Consume(p, source).Capture(func(context.Context, int) error { return glow.ErrNodeGoingAway }, pipe.Key("leaves"))
	err := p.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "leaves") {
		t.Errorf("got %v, want an error with the step", err)
	}
	source.check(t, "release 1")
}

// Middleware and the log see the items as they are, and items stay accounted for when middleware drops or repeats them.
func TestConsumeMiddleware(t *testing.T) {
	var mu sync.Mutex
	var log bytes.Buffer
	seen := make(map[string]int)
	see := func(node string, data any) {
		mu.Lock()
		defer mu.Unlock()
		seen[fmt.Sprintf("%s %T", node, data)]++
	}
	p := pipe.New(
		glow.Logger(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: glow.LevelData}))),
		glow.Middleware(func(node string, next glow.NodeFunc) glow.NodeFunc {
			return func(ctx context.Context, data any, emit func(any)) error {
				see(node+" in", data)
				return next(ctx, data, func(out any) {
					see(node+" out", out)
					switch {
					case node == "source" && out == 1, node == "batch" && len(out.([]int)) > 5:
						return
					case node == "map":
						emit(out)
					}
					emit(out)
				})
			}
		}),
	)
	source := &mail{n: 3}
	pipe.Batch(pipe.Consume(p, source, pipe.Key("source")).Map(same, pipe.Key("map")), 2, time.Second, pipe.Key("batch")).
		Capture(ignore, pipe.Key("capture"))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	source.check(t, "ack 1", "ack 2", "ack 3")
	for _, want := range []string{"map in int", "map out int", "source out int", "batch out []int", "capture in []int"} {
		if seen[want] == 0 {
			t.Errorf("no %q in %v", want, seen)
		}
	}
	if len(seen) != 7 { // these, and the two without data
		t.Errorf("middleware has seen something else: %v", seen)
	}
	if s := log.String(); !strings.Contains(s, "data=3") || strings.Contains(s, "ticket") || strings.Contains(s, "0x") {
		t.Errorf("log doesn't show the items as they are:\n%s", s)
	}
}

func TestConsumeMiddlewareLosesContext(t *testing.T) {
	p := pipe.New(glow.Middleware(func(_ string, next glow.NodeFunc) glow.NodeFunc {
		return func(_ context.Context, data any, emit func(any)) error { return next(context.Background(), data, emit) }
	}))
	pipe.Consume(p, &mail{n: 1}).Capture(ignore)
	if err := p.Run(context.Background()); err == nil {
		t.Error("want an error")
	}
}
