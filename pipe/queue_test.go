package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os/exec"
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

// hooked is a queue with a Publish that can be changed.
type hooked struct {
	*memqueue.Queue
	publish func(ctx context.Context, messages []pipe.Message) error // called first
	after   func() error                                             // called after the messages are stored
}

func (q *hooked) Publish(ctx context.Context, messages ...pipe.Message) error {
	if q.publish != nil {
		if err := q.publish(ctx, messages); err != nil {
			return err
		}
	}
	if err := q.Queue.Publish(ctx, messages...); err != nil {
		return err
	}
	if q.after != nil {
		return q.after()
	}
	return nil
}

// stopAfter returns a function for Capture that stops the pipeline after n calls.
func stopAfter[T any](p *pipe.Pipeline, n int, f func(context.Context, T)) func(context.Context, T) error {
	return func(ctx context.Context, item T) error {
		f(ctx, item)
		if n--; n == 0 {
			go func() { _ = p.Stop() }()
		}
		return nil
	}
}

func withGrace() *pipe.Pipeline {
	return pipe.New(glow.StopGracetime(time.Minute))
}

// Queues depend on pipe, never the other way around.
func TestPipeKnowsNoQueue(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skip("go list doesn't work here:", err)
	}
	for dep := range strings.Lines(string(out)) {
		if strings.Contains(dep, "glow/pipe/") {
			t.Errorf("pipe imports %s", dep)
		}
	}
}

func TestDecode(t *testing.T) {
	type order struct{ N int }
	queue := memqueue.New()
	for i, body := range []string{`{"N": 1}`, `{"N": `, `{"N": 3}`} {
		if err := queue.Publish(context.Background(), pipe.Message{ID: fmt.Sprintf("m%d", i+1), Body: []byte(body)}); err != nil {
			t.Fatal(err)
		}
	}
	p := withGrace()
	var mu sync.Mutex
	var got []string
	stop := stopAfter(p, 3, func(context.Context, string) {})
	add := func(ctx context.Context, what string) error {
		mu.Lock()
		defer mu.Unlock()
		id, attempt := pipe.DeliveryOf(ctx)
		got = append(got, fmt.Sprintf("%s %s %d", what, id, attempt))
		return stop(ctx, what)
	}
	orders, unreadable := pipe.Decode(pipe.Consume(p, queue), pipe.JSON[order](), pipe.Key("decode"))
	orders.Capture(func(ctx context.Context, o order) error { return add(ctx, fmt.Sprint(o.N)) })
	unreadable.Capture(func(ctx context.Context, f pipe.Failed[pipe.Message]) error {
		return add(ctx, "bad "+string(f.Item.Body))
	})
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{`1 m1 1`, `3 m3 1`, `bad {"N":  m2 1`}; !slices.Equal(got, want) {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
	if queue.Len() != 0 {
		t.Errorf("%d messages are left", queue.Len())
	}
}

func TestThrough(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		source, queue := &mail{n: 3, endless: true}, memqueue.New()
		got := &ids{}
		s, unreadable := pipe.Through(pipe.Consume(p, source).Map(same, pipe.Key("map")), queue, pipe.JSON[int](), pipe.Key("save"))
		unreadable.Capture(ignore)
		s.Capture(stopAfter(p, 3, func(ctx context.Context, n int) {
			time.Sleep(time.Second)
			// The source knows that the items are safe, although they are not processed yet
			source.check(t, "ack 1", "ack 2", "ack 3")
			got.add(ctx)
		}))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if want := []string{"m1/map.0 1", "m2/map.0 1", "m3/map.0 1"}; !slices.Equal(got.got, want) {
			t.Errorf("got %q, want %q", got.got, want)
		}
		if queue.Len() != 0 {
			t.Errorf("%d messages are left", queue.Len())
		}
		var keys []string
		for _, s := range p.Stats() {
			keys = append(keys, fmt.Sprintf("%s %d %d", s.Step, s.In, s.Out))
		}
		if want := []string{"save 3 0", "save-receive 0 3", "save-decode 3 3"}; !slices.Equal(keys[2:5], want) {
			t.Errorf("got steps %q, want %q", keys[2:5], want)
		}
	})
}

// Items that arrive while others are being published go together, and nobody waits for more.
func TestThroughGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		var sizes []int
		queue := &hooked{Queue: memqueue.New(), publish: func(_ context.Context, m []pipe.Message) error {
			sizes = append(sizes, len(m))
			time.Sleep(time.Second)
			return nil
		}}
		s, unreadable := pipe.Through(pipe.Read(p, numbers(2500)), queue, pipe.JSON[int]())
		unreadable.Capture(ignore)
		s.Capture(stopAfter(p, 2500, func(context.Context, int) {}))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if want := []int{1, 1000, 1000, 499}; !slices.Equal(sizes, want) {
			t.Errorf("got groups of %v, want %v", sizes, want)
		}
	})
}

func TestThroughFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		source, queue := &mail{n: 100}, memqueue.New(memqueue.MaxMessages(3))
		s, unreadable := pipe.Through(pipe.Consume(p, source), queue, pipe.JSON[int]())
		unreadable.Capture(ignore)
		var got []int
		s.Capture(stopAfter(p, 100, func(_ context.Context, n int) {
			time.Sleep(10 * ms)
			got = append(got, n)
		}))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(got) != 100 || !slices.IsSorted(got) {
			t.Errorf("got %v, want 1 to 100", got)
		}
		if source.calls != 100 {
			t.Errorf("got %d calls of the source, want 100", source.calls)
		}
	})
}

// Nothing is taken out of the queue once the run is stopped, so items go back instead of waiting for the end of the grace
// period.
func TestThroughStopWhenFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		source, queue := &mail{n: 5, endless: true}, memqueue.New(memqueue.MaxMessages(2))
		s, unreadable := pipe.Through(pipe.Consume(p, source), queue, pipe.JSON[int](), pipe.MaxInFlight(1))
		unreadable.Capture(ignore)
		s.Capture(func(context.Context, int) error {
			time.Sleep(3 * time.Second)
			return nil
		})
		time.AfterFunc(2*time.Second, func() { _ = p.Stop() })
		begin := time.Now()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begin); took != 3*time.Second {
			t.Errorf("took %s, want 3s", took)
		}
		source.check(t, "ack 1", "ack 2", "release 3 uncounted", "release 4 uncounted", "release 5 uncounted")
		if queue.Len() != 1 {
			t.Errorf("%d messages are left, want 1", queue.Len())
		}
	})
}

// One of the two parts of the item is in the queue, and the other one didn't fit. So the item is not done.
func TestThroughStopWithPartPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		source, queue := &mail{n: 1, endless: true}, memqueue.New(memqueue.MaxMessages(1))
		twice := pipe.Consume(p, source).Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
			emit(n)
			emit(n)
			return nil
		})
		s, unreadable := pipe.Through(twice, queue, pipe.JSON[int]())
		unreadable.Capture(ignore)
		s.Capture(func(context.Context, int) error {
			time.Sleep(time.Minute)
			return nil
		})
		time.AfterFunc(time.Second, func() { _ = p.Stop() })
		_ = p.Run(context.Background())
		source.check(t, "release 1 uncounted")
	})
}

func TestThroughPublishFails(t *testing.T) {
	errDown := errors.New("queue is down")
	synctest.Test(t, func(t *testing.T) {
		p := pipe.New()
		source := &mail{n: 2, endless: true}
		queue := &hooked{Queue: memqueue.New(), publish: func(context.Context, []pipe.Message) error {
			time.Sleep(time.Second) // until the second item is there
			return errDown
		}}
		s, unreadable := pipe.Through(pipe.Consume(p, source), queue, pipe.JSON[int](), pipe.Key("save"))
		unreadable.Capture(ignore)
		s.Capture(ignore)
		err := p.Run(context.Background())
		if node := (*glow.NodeError)(nil); !errors.Is(err, errDown) || !errors.As(err, &node) || node.Node != "save" {
			t.Errorf("got %v", err)
		}
		// The queue is to blame, not the items
		source.check(t, "release 1 uncounted", "release 2 uncounted")
	})
}

func TestThroughRetry(t *testing.T) {
	p := withGrace()
	var tried []string
	queue := &hooked{Queue: memqueue.New(), publish: func(_ context.Context, m []pipe.Message) error {
		tried = append(tried, m[0].ID)
		if len(tried) < 3 {
			return errors.New("queue is busy")
		}
		return nil
	}}
	got := &ids{}
	s, unreadable := pipe.Through(pipe.Read(p, numbers(1)), queue, pipe.JSON[int](), pipe.Retry(2, nil), pipe.Key("save"))
	unreadable.Capture(ignore)
	s.Capture(stopAfter(p, 1, func(ctx context.Context, _ int) { got.add(ctx) }))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An item of Read has no ID. It gets one that stays the same, because a failed call may have stored it.
	if len(tried) != 3 || tried[0] == "" || tried[0] != tried[1] || tried[1] != tried[2] || got.got[0] != tried[0]+" 1" {
		t.Errorf("published as %q, received as %q", tried, got.got)
	}
	if s := p.Stats()[1]; s.Step != "save" || s.Retries != 2 {
		t.Errorf("got %+v", s)
	}
}

// If the process ends after an item was published and before it is acknowledged, there are two copies with the same ID.
func TestThroughCopies(t *testing.T) {
	errCrash := errors.New("crash")
	queue := &hooked{Queue: memqueue.New(), after: func() error { return errCrash }}
	source := &mail{n: 1}
	got := &ids{}
	for run := range 2 {
		p := withGrace()
		s, unreadable := pipe.Through(pipe.Consume(p, source).Map(same, pipe.Key("map")), queue, pipe.JSON[int]())
		unreadable.Capture(ignore)
		if run == 0 {
			s.Filter(func(int) bool { return true }).Map(func(ctx context.Context, _ int, _ pipe.Emit[int]) error {
				<-ctx.Done() // it doesn't get done in this run
				return nil
			}).Capture(ignore)
			if err := p.Run(context.Background()); !errors.Is(err, errCrash) {
				t.Fatalf("got %v", err)
			}
			source.check(t, "release 1 uncounted")
			queue.after, source.log = nil, nil
			continue
		}
		s.Capture(stopAfter(p, 2, func(ctx context.Context, _ int) {
			id, _ := pipe.DeliveryOf(ctx)
			got.got = append(got.got, id)
		}))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	source.check(t, "ack 1")
	if !slices.Equal(got.got, []string{"m1/map.0", "m1/map.0"}) {
		t.Errorf("got %q, want the same ID twice", got.got)
	}
}

// What is published before the end of a run is processed in the next one.
func TestThroughNextRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		source, queue := &mail{n: 10}, memqueue.New()
		s, unreadable := pipe.Through(pipe.Consume(p, source), queue, pipe.JSON[int](), pipe.MaxInFlight(1))
		unreadable.Capture(ignore)
		count := s.Peek(func(int) { time.Sleep(time.Second) }).Count()
		total := 0
		for _, stop := range []time.Duration{3500 * ms, time.Hour} {
			time.AfterFunc(stop, func() { _ = p.Stop() })
			if err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			total += count.Value()
			source.n = 0
		}
		if total != 10 || queue.Len() != 0 {
			t.Errorf("got %d items, %d are left", total, queue.Len())
		}
	})
}

func TestQueueErrors(t *testing.T) {
	through := func(s pipe.Stream[int], q pipe.Queue, c pipe.Codec[int], opt ...pipe.StepOpt) pipe.Stream[int] {
		ok, unreadable := pipe.Through(s, q, c, opt...)
		unreadable.Capture(ignore)
		return ok
	}
	json := pipe.JSON[int]()
	for name, tc := range map[string]struct {
		build func(p *pipe.Pipeline)
		want  error
	}{
		"same queue": {func(p *pipe.Pipeline) {
			q := memqueue.New()
			through(through(pipe.Read(p, numbers(1)), q, json), q, json).Capture(ignore)
		}, pipe.ErrQueueReused},
		"same queue in Consume": {func(p *pipe.Pipeline) {
			q := memqueue.New()
			pipe.Consume(p, q).Capture(ignore)
			through(pipe.Read(p, numbers(1)), q, json).Capture(ignore)
		}, pipe.ErrQueueReused},
		"no queue": {func(p *pipe.Pipeline) {
			through(pipe.Read(p, numbers(1)), nil, json).Capture(ignore)
		}, glow.ErrNodeFunctionMissing},
		"no codec": {func(p *pipe.Pipeline) {
			through(pipe.Read(p, numbers(1)), memqueue.New(), nil).Capture(ignore)
		}, glow.ErrNodeFunctionMissing},
		"bad MaxInFlight": {func(p *pipe.Pipeline) {
			through(pipe.Read(p, numbers(1)), memqueue.New(), json, pipe.MaxInFlight(0)).Capture(ignore)
		}, pipe.ErrBadMaxInFlight},
		"Batch without a time limit": {func(p *pipe.Pipeline) {
			pipe.Batch(through(pipe.Read(p, numbers(1)), memqueue.New(), json), 10, 0).Capture(ignore)
		}, pipe.ErrBadBatch},
		"item can't be encoded": {func(p *pipe.Pipeline) {
			through(pipe.Read(p, numbers(1)), memqueue.New(), badCodec{}).Capture(ignore)
		}, errEncode},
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

// The queue refuses one message for good. The others are published, and only the bad one is to blame.
func TestThroughBadMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errBad := errors.New("too large")
		p := pipe.New()
		source := &mail{n: 50, endless: true}
		queue := &hooked{Queue: memqueue.New(), publish: func(_ context.Context, m []pipe.Message) error {
			time.Sleep(time.Second)
			if slices.ContainsFunc(m, func(m pipe.Message) bool { return m.ID == "m33" }) {
				return pipe.Permanent(errBad)
			}
			return nil
		}}
		s, unreadable := pipe.Through(pipe.Consume(p, source), queue, pipe.JSON[int]())
		unreadable.Capture(ignore)
		s.Capture(ignore)
		if err := p.Run(context.Background()); !errors.Is(err, errBad) {
			t.Fatalf("got %v", err)
		}
		acked := 0
		for _, what := range source.log {
			switch {
			case strings.HasPrefix(what, "ack"):
				acked++
			case (what == "release 33") == strings.HasSuffix(what, " uncounted"):
				t.Errorf("got %q", what)
			}
		}
		if acked < 30 || !slices.Contains(source.log, "release 33") {
			t.Errorf("got %v", source.log)
		}
	})
}

// Replicas also decode, so slow messages don't wait for each other.
func TestThroughReplicas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		s, unreadable := pipe.Through(pipe.Read(p, numbers(40)), memqueue.New(), slowCodec{pipe.JSON[int]()}, pipe.Replicas(4))
		unreadable.Capture(ignore)
		s.Capture(stopAfter(p, 40, func(context.Context, int) {}))
		begin := time.Now()
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(begin); took != 10*time.Second {
			t.Errorf("took %s, want 10s", took)
		}
	})
}

type slowCodec struct{ pipe.Codec[int] }

func (c slowCodec) Decode(b []byte) (int, error) {
	time.Sleep(time.Second)
	return c.Codec.Decode(b)
}

var errEncode = errors.New("can't encode")

type badCodec struct{}

func (badCodec) Encode(int) ([]byte, error) { return nil, errEncode }
func (badCodec) Decode([]byte) (int, error) { return 0, nil }

// Runs end in all kinds of ways, and nothing may be lost between two queues.
func TestThroughRandom(t *testing.T) {
	const items = 300
	errRun := errors.New("run fails")
	for seed := range 30 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			rnd := rand.New(rand.NewPCG(uint64(seed), 0))
			in, mid := memqueue.New(), &hooked{Queue: memqueue.New(memqueue.MaxMessages(1 + rnd.IntN(40)))}
			mid.after = func() error {
				if rand.IntN(20) == 0 {
					return errRun
				}
				return nil
			}
			for i := range items {
				if err := in.Publish(ctx, pipe.Message{ID: fmt.Sprint(i), Body: fmt.Append(nil, i)}); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			stored := make(map[string]int)
			for in.Len()+mid.Len() > 0 {
				p := pipe.New(glow.StopGracetime(time.Duration(rnd.IntN(2)) * 10 * time.Second))
				numbers, bad := pipe.Decode(pipe.Consume(p, in, pipe.MaxInFlight(1+rnd.IntN(50))), pipe.JSON[int]())
				bad.Redeliver(nil)
				halves := numbers.Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
					emit(n)
					emit(-n)
					return nil
				}, pipe.Key("split"), pipe.Replicas(1+rnd.IntN(3)))
				saved, bad := pipe.Through(halves, mid, pipe.JSON[int](), pipe.Replicas(1+rnd.IntN(3)))
				bad.Redeliver(nil)
				pipe.TryCapture(saved, func(ctx context.Context, n int) error {
					switch rand.IntN(50) {
					case 0:
						return errors.New("later")
					case 1:
						go func() { _ = p.Stop() }()
					}
					id, _ := pipe.DeliveryOf(ctx)
					mu.Lock()
					defer mu.Unlock()
					stored[id] = n
					return nil
				}, pipe.Replicas(4)).Redeliver(nil)
				timer := time.AfterFunc(200*ms, func() { _ = p.Stop() }) // when nothing is left
				err := p.Run(ctx)
				timer.Stop()
				if err != nil && !errors.Is(err, errRun) {
					t.Fatalf("%v, %d and %d messages are left", err, in.Len(), mid.Len())
				}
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
