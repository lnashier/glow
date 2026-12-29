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
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// TestRandom builds pipelines of random shapes, ends their runs in different ways, and compares what comes out with a
// simple model. To repeat a failure, run its seed:
//
//	go test ./pipe -run TestRandom/seed=42 -count 100
func TestRandom(t *testing.T) {
	seeds := 400
	if testing.Short() {
		seeds = 50
	}
	for seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			testRandom(t, uint64(seed), false, false)
		})
	}
}

// TestRandomConsume does the same with sources that have to be told when an item is done.
func TestRandomConsume(t *testing.T) {
	seeds := 400
	if testing.Short() {
		seeds = 50
	}
	for seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			testRandom(t, uint64(seed), true, false)
		})
	}
}

// TestRandomLost does the same with sources that take items back now and then.
func TestRandomLost(t *testing.T) {
	seeds := 400
	if testing.Short() {
		seeds = 50
	}
	for seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			testRandom(t, uint64(seed), true, true)
		})
	}
}

// FuzzRandom tries new shapes for as long as it is told to:
//
//	go test ./pipe -fuzz FuzzRandom -fuzztime 1m
func FuzzRandom(f *testing.F) {
	f.Add(uint64(1000), false, false)
	f.Add(uint64(1000), true, false)
	f.Add(uint64(1000), true, true)
	f.Fuzz(testRandom)
}

var errRandom = errors.New("random failure")

// How a run ends.
const (
	complete = iota // all the input is processed
	graceful        // stopped with a grace period
	sudden          // the context is done
	failed          // a step fails
	endings
)

// randomPipe is a pipeline together with a model of it.
type randomPipe struct {
	*pipe.Pipeline
	rnd   *rand.Rand
	shape []string // describes the pipeline
	n     int      // number of steps, used for keys

	ending  int
	endAt   int64 // number of items after which the run is ended
	end     func()
	seen    atomic.Int64
	sources []*source
	streams []modeled // not used yet
	leaves  []func(t *testing.T, whole bool)

	consume   bool // set if the sources have to be told when an item is done
	loses     bool // set if they take items back
	ackedOnly bool // makes the model look only at items that were acknowledged

	redelivers bool // set if there is a Redeliver
	takes      bool // set if there is a Take
	batches    []func(t *testing.T)
}

// modeled is a stream that knows what should be in it.
type modeled struct {
	pipe.Stream[int]
	want    func() []int // depends on what the sources have emitted in the last run
	ordered bool
	loose   bool // made of failed items, which TryMap may leave out once a Take has enough results
}

type source struct {
	size     int
	replicas int
	mu       sync.Mutex
	emitted  []int

	// For Consume
	accepted, acked, released, counted int
	calls                              map[int]int // of Ack and Release for each item
	ackedItems                         []int
	over                               bool

	loses bool // set if it takes items back
	lost  int
}

// deliver emits an item, and keeps track of what happens to it.
func (s *source) deliver(t *testing.T, n int, emit func(pipe.Delivery[int]) bool) bool {
	var taken context.Context
	lose := func() {}
	if s.loses {
		taken, lose = context.WithCancel(context.Background())
	}
	told := func(ctx context.Context, what *int, counted bool) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() != nil {
			t.Errorf("%d: context of the call is done", n)
		}
		if s.over {
			t.Errorf("%d: called after the run", n)
		}
		*what++
		s.calls[n]++
		lose() // to clean up, as an adapter may do
		if counted {
			s.counted++
		}
		return nil
	}
	ok := emit(pipe.Delivery[int]{
		Item:    n,
		Context: taken,
		Ack: func(ctx context.Context) error {
			s.mu.Lock()
			s.ackedItems = append(s.ackedItems, n)
			s.mu.Unlock()
			return told(ctx, &s.acked, false)
		},
		Release: func(ctx context.Context, r pipe.Redelivery) error { return told(ctx, &s.released, !r.Uncounted) },
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok {
		s.accepted++
		if s.loses && rand.IntN(10) == 0 {
			s.lost++
			time.AfterFunc(time.Duration(rand.IntN(300))*time.Microsecond, lose)
		}
	} else {
		// It still belongs to the source
		i := slices.Index(s.emitted, n)
		s.emitted = slices.Delete(s.emitted, i, i+1)
	}
	return ok
}

func (s *source) reset() {
	*s = source{size: s.size, replicas: s.replicas, loses: s.loses, calls: make(map[int]int)}
}

// check looks at the calls of Ack and Release in one run.
func (s *source) check(t *testing.T, whole bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over = true
	if s.acked+s.released != s.accepted {
		t.Errorf("%d items accepted, %d acknowledged and %d released", s.accepted, s.acked, s.released)
	}
	for n, calls := range s.calls {
		if calls > s.replicas {
			t.Errorf("%d: %d calls for %d deliveries", n, calls, s.replicas)
		}
	}
	if whole && s.released > 0 {
		t.Errorf("%d items released, although all of them are done", s.released)
	}
}

// sourceFunc is a Source made of a function.
type sourceFunc[T any] func(context.Context, func(pipe.Delivery[T]) bool) error

func (f sourceFunc[T]) Receive(ctx context.Context, emit func(pipe.Delivery[T]) bool) error {
	return f(ctx, emit)
}

func (r *randomPipe) key(kind string, opts ...string) pipe.StepOpt {
	r.n++
	key := fmt.Sprintf("%s%d", kind, r.n)
	r.shape = append(r.shape, key+strings.Join(opts, ""))
	return pipe.Key(key)
}

// opts returns random options, and whether data stays in order.
func (r *randomPipe) opts(kind string) ([]pipe.StepOpt, bool) {
	replicas, buffer := 1, 0
	if r.rnd.IntN(3) == 0 {
		replicas = 2 + r.rnd.IntN(3)
	}
	if r.rnd.IntN(3) == 0 {
		buffer = r.rnd.IntN(20)
	}
	key := r.key(kind, fmt.Sprintf("(r%d,b%d)", replicas, buffer))
	return []pipe.StepOpt{key, pipe.Replicas(replicas), pipe.Buffer(buffer)}, replicas == 1
}

// tick is called by functions of the steps, and ends the run at some point.
func (r *randomPipe) tick() error {
	if r.seen.Add(1) != r.endAt {
		return nil
	}
	switch r.ending {
	case graceful, sudden:
		r.end()
	case failed:
		return errRandom
	}
	return nil
}

func (r *randomPipe) addSource(t *testing.T) {
	src := &source{size: r.rnd.IntN(200), replicas: 1 + r.rnd.IntN(2), loses: r.loses}
	r.sources = append(r.sources, src)
	first := len(r.sources) * 1000
	receive := func(ctx context.Context, emit pipe.Emit[int]) error {
		for i := range src.size {
			if ctx.Err() != nil {
				return nil
			}
			src.mu.Lock()
			src.emitted = append(src.emitted, first+i)
			src.mu.Unlock()
			if !emit(first + i) {
				return nil
			}
		}
		return nil
	}
	want := func() []int {
		if r.ackedOnly {
			return src.ackedItems
		}
		return src.emitted
	}
	var read pipe.Stream[int]
	if r.consume {
		inFlight := 1 + r.rnd.IntN(50)
		read = pipe.Consume(r.Pipeline, sourceFunc[int](func(ctx context.Context, emit func(pipe.Delivery[int]) bool) error {
			return receive(ctx, func(n int) bool { return src.deliver(t, n, emit) })
		}), r.key("consume", fmt.Sprintf("(%d,r%d,m%d)", src.size, src.replicas, inFlight)), pipe.Replicas(src.replicas), pipe.MaxInFlight(inFlight))
	} else {
		read = pipe.Read(r.Pipeline, receive, r.key("read", fmt.Sprintf("(%d,r%d)", src.size, src.replicas)), pipe.Replicas(src.replicas))
	}
	r.streams = append(r.streams, modeled{read, want, src.replicas == 1, false})
}

// take removes a random stream that is not used yet. It may also leave it there to be used once more.
func (r *randomPipe) take() modeled {
	i := r.rnd.IntN(len(r.streams))
	s := r.streams[i]
	if r.rnd.IntN(4) > 0 {
		r.streams = slices.Delete(r.streams, i, i+1)
	}
	return s
}

// each returns what a function makes from the data.
func each(want func() []int, f func(int) []int) func() []int {
	return func() []int {
		var all []int
		for _, n := range want() {
			all = append(all, f(n)...)
		}
		return all
	}
}

func (r *randomPipe) addStep() {
	s := r.take()
	k := 2 + r.rnd.IntN(4)
	// split makes zero to two items
	split := func(n int) []int { return []int{n, n + 1}[:n%k%3] }
	same := func(n int) []int { return []int{n} }
	add := func(st pipe.Stream[int], want func() []int, ordered bool) {
		r.streams = append(r.streams, modeled{st, want, ordered, s.loose})
	}
	// flaky fails now and then, so it needs a retry
	flaky := func(_ context.Context, n int, emit pipe.Emit[int]) error {
		for _, out := range split(n) {
			emit(out)
		}
		if rand.IntN(5) == 0 {
			return errors.New("try again")
		}
		return nil
	}
	apply := func(next func(context.Context, int, pipe.Emit[int]) error) func(context.Context, int, pipe.Emit[int]) error {
		return func(ctx context.Context, n int, emit pipe.Emit[int]) error {
			if err := r.tick(); err != nil {
				return pipe.Permanent(err)
			}
			return next(ctx, n, emit)
		}
	}
	retry := pipe.Retry(1000, nil)

	switch r.rnd.IntN(8) {
	case 0:
		opts, ordered := r.opts("map")
		add(s.Map(apply(func(_ context.Context, n int, emit pipe.Emit[int]) error {
			for _, out := range split(n) {
				emit(out)
			}
			return nil
		}), opts...), each(s.want, split), s.ordered && ordered)
	case 1:
		opts, ordered := r.opts("retry")
		add(s.Map(apply(flaky), append(opts, retry)...), each(s.want, split), s.ordered && ordered)
	case 2:
		opts, ordered := r.opts("filter")
		keep := func(n int) bool { return n%k != 0 }
		add(s.Filter(keep, opts...), each(s.want, func(n int) []int {
			if keep(n) {
				return same(n)
			}
			return nil
		}), s.ordered && ordered)
	case 3:
		// Some items always fail, and go to a stream of their own
		opts, ordered := r.opts("try")
		bad := func(n int) bool { return n%k == 1 }
		ok, failures := pipe.TryMap(s.Stream, func(ctx context.Context, n int, emit pipe.Emit[int]) error {
			if bad(n) {
				emit(-1) // must be dropped
				return pipe.Permanent(errors.New("bad item"))
			}
			return flaky(ctx, n, emit)
		}, append(opts, retry)...)
		add(ok, each(s.want, func(n int) []int {
			if bad(n) {
				return nil
			}
			return split(n)
		}), s.ordered && ordered)
		items := failures.Map(func(_ context.Context, f pipe.Failed[int], emit pipe.Emit[int]) error {
			emit(f.Item)
			return nil
		}, r.key("failures"))
		add(items, each(s.want, func(n int) []int {
			if bad(n) {
				return same(n)
			}
			return nil
		}), s.ordered && ordered)
		r.streams[len(r.streams)-1].loose = true
	case 4:
		opts, ordered := r.opts("batch")
		size, wait := 1+r.rnd.IntN(10), time.Duration(r.rnd.IntN(2))*time.Millisecond
		if r.consume {
			wait = time.Millisecond // a limit is needed
		}
		batches := pipe.Batch(s.Stream, size, wait, opts...)
		var items, short atomic.Int64
		add(batches.Map(func(_ context.Context, b []int, emit pipe.Emit[int]) error {
			items.Add(int64(len(b)))
			if len(b) < size && wait == 0 {
				short.Add(1)
			}
			for _, n := range b {
				emit(n)
			}
			return nil
		}, r.key("unbatch")), s.want, s.ordered && ordered)
		name := r.shape[len(r.shape)-1]
		r.batches = append(r.batches, func(t *testing.T) {
			// A batch that is not full means that there is no more input, not that the run has ended
			if got, want := int(items.Swap(0)), len(s.want()); short.Swap(0) > 0 && ordered && !r.takes && got != want {
				t.Errorf("%s: an incomplete batch was sent after %d of %d items", name, got, want)
			}
		})
	case 5:
		opts, _ := r.opts("batchby")
		size, wait := 1+r.rnd.IntN(10), time.Duration(r.rnd.IntN(2))*time.Millisecond
		if r.consume {
			wait = time.Millisecond
		}
		batches := pipe.BatchBy(s.Stream, func(n int) int { return n % 7 }, size, wait, append(opts, pipe.MaxOpen(1+r.rnd.IntN(9)))...)
		add(batches.Map(func(_ context.Context, b pipe.KeyBatch[int, int], emit pipe.Emit[int]) error {
			for _, n := range b.Items {
				if n%7 != b.Key {
					return fmt.Errorf("%d in the batch of %d", n, b.Key)
				}
				emit(n)
			}
			return nil
		}, r.key("unbatch")), s.want, false)
	case 6:
		other := r.streams
		if len(other) == 0 {
			other = []modeled{s}
		}
		o := other[r.rnd.IntN(len(other))]
		r.n++
		key := fmt.Sprintf("merge%d", r.n)
		r.shape = append(r.shape, key)
		add(pipe.MergeAs(key, s.Stream, o.Stream), func() []int { return slices.Concat(s.want(), o.want()) }, false)
		r.streams[len(r.streams)-1].loose = s.loose || o.loose
	case 7:
		opts, ordered := r.opts("peek")
		add(s.Peek(func(int) { _ = 0 }, opts...), s.want, s.ordered && ordered)
	}
}

// addLeaf ends a stream, and checks what has arrived.
func (r *randomPipe) addLeaf(s modeled) {
	if r.consume && r.rnd.IntN(8) == 0 {
		r.key("redeliver")
		name := r.shape[len(r.shape)-1]
		s.Redeliver(nil, pipe.Key(name))
		r.redelivers = true
		r.leaves = append(r.leaves, func(t *testing.T, _ bool) {
			r.ackedOnly = true
			defer func() { r.ackedOnly = false }()
			if want := s.want(); len(want) > 0 && !(s.loose && r.takes) {
				t.Errorf("%s: %v are acknowledged, but have to be delivered again", name, want)
			}
		})
		return
	}
	limit := -1
	if r.rnd.IntN(5) == 0 {
		limit = r.rnd.IntN(50)
		r.takes = true
		opts, ordered := r.opts(fmt.Sprintf("take%d-", limit))
		s.Stream, s.ordered = s.Take(limit, opts...), s.ordered && ordered
	}
	opts, ordered := r.opts("capture")
	var mu sync.Mutex
	var got []int
	s.Capture(func(_ context.Context, n int) error {
		if err := r.tick(); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		got = append(got, n)
		return nil
	}, opts...)

	name := r.shape[len(r.shape)-1]
	r.leaves = append(r.leaves, func(t *testing.T, whole bool) {
		want := s.want()
		whole = whole && !(s.loose && r.takes)
		switch {
		case limit >= 0:
			if extra := without(got, want); len(extra) > 0 {
				t.Errorf("%s: got %v, which should not be there", name, extra)
			}
			if whole && len(got) != min(limit, len(want)) {
				t.Errorf("%s: got %d items, want %d of %d", name, len(got), limit, len(want))
			}
		case whole && s.ordered && ordered:
			if !slices.Equal(got, want) {
				t.Errorf("%s: got %v, want %v in this order", name, got, want)
			}
		default:
			if extra := without(got, want); len(extra) > 0 {
				t.Errorf("%s: got %v, which should not be there", name, extra)
			}
			if missing := without(want, got); whole && len(missing) > 0 {
				t.Errorf("%s: %v are lost", name, missing)
			}
		}
		if r.consume && limit < 0 && !(s.loose && r.takes) {
			r.ackedOnly = true
			if missing := without(s.want(), got); len(missing) > 0 {
				t.Errorf("%s: %v are lost, their items were acknowledged too early", name, missing)
			}
			r.ackedOnly = false
		}
		got = nil
	})
}

// without returns the items of a that are not in b. Every item of b counts once.
func without(a, b []int) []int {
	count := make(map[int]int)
	for _, n := range b {
		count[n]++
	}
	var left []int
	for _, n := range a {
		if count[n]--; count[n] < 0 {
			left = append(left, n)
		}
	}
	return left
}

func testRandom(t *testing.T, seed uint64, consume, loses bool) {
	rnd := rand.New(rand.NewPCG(seed, 0))
	grace := time.Duration(0)
	if rnd.IntN(2) == 0 {
		grace = 20 * time.Second
	}
	r := &randomPipe{Pipeline: pipe.New(glow.StopGracetime(grace)), rnd: rnd, consume: consume, loses: loses}
	for range 1 + rnd.IntN(2) {
		r.addSource(t)
	}
	for range rnd.IntN(8) {
		r.addStep()
	}
	for len(r.streams) > 0 {
		s := r.streams[0]
		r.streams = r.streams[1:]
		r.addLeaf(s)
	}
	defer func() {
		if t.Failed() {
			t.Logf("grace %s, steps: %s", grace, strings.Join(r.shape, " "))
		}
	}()

	for run := range 4 {
		r.ending = rnd.IntN(endings)
		if r.ending == graceful && grace == 0 {
			r.ending = complete
		}
		r.endAt = 1 + int64(rnd.IntN(300))
		r.seen.Store(0)
		for _, src := range r.sources {
			src.reset()
		}
		var stopping sync.WaitGroup
		ctx, cancel := context.WithCancel(context.Background())
		r.end = cancel
		if r.ending == graceful {
			r.end = func() { stopping.Go(func() { _ = r.Stop() }) }
		}

		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		var err error
		select {
		case err = <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("run %d (ending %d) hangs", run, r.ending)
		}
		cancel()
		stopping.Wait() // a late Stop would end the next run

		want := map[int]error{sudden: context.Canceled, failed: errRandom}[r.ending]
		if err != nil && !errors.Is(err, want) {
			t.Errorf("run %d (ending %d): %v, want %v", run, r.ending, err, want)
		}
		lost := 0
		for _, src := range r.sources {
			lost += src.lost
		}
		if err == nil && r.ending == failed && r.seen.Load() >= r.endAt && !r.takes && lost == 0 {
			// With a Take, the item that fails may be one that is not needed. The error of a lost item doesn't matter either
			t.Errorf("run %d: the failure is not reported", run)
		}
		for _, check := range r.leaves {
			check(t, err == nil && lost == 0)
		}
		for _, check := range r.batches {
			check(t)
		}
		if consume {
			counted := 0
			for _, src := range r.sources {
				src.check(t, err == nil && r.ending == complete && !r.takes && !r.redelivers && lost == 0)
				counted += src.counted
			}
			if errors.Is(err, errRandom) && counted == 0 {
				t.Errorf("run %d: no attempt was counted for the item that failed", run)
			}
		}
		if t.Failed() {
			t.Fatalf("run %d (ending %d) failed", run, r.ending)
		}
	}
}
