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
			testRandom(t, uint64(seed))
		})
	}
}

// FuzzRandom tries new shapes for as long as it is told to:
//
//	go test ./pipe -fuzz FuzzRandom -fuzztime 1m
func FuzzRandom(f *testing.F) {
	f.Add(uint64(1000))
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

	takes   bool // set if there is a Take
	batches []func(t *testing.T)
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

func (r *randomPipe) addSource() {
	src := &source{size: r.rnd.IntN(200), replicas: 1 + r.rnd.IntN(2)}
	r.sources = append(r.sources, src)
	first := len(r.sources) * 1000
	read := pipe.Read(r.Pipeline, func(ctx context.Context, emit pipe.Emit[int]) error {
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
	}, r.key("read", fmt.Sprintf("(%d,r%d)", src.size, src.replicas)), pipe.Replicas(src.replicas))
	r.streams = append(r.streams, modeled{read, func() []int { return src.emitted }, src.replicas == 1, false})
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

func testRandom(t *testing.T, seed uint64) {
	rnd := rand.New(rand.NewPCG(seed, 0))
	grace := time.Duration(0)
	if rnd.IntN(2) == 0 {
		grace = 20 * time.Second
	}
	r := &randomPipe{Pipeline: pipe.New(glow.StopGracetime(grace)), rnd: rnd}
	for range 1 + rnd.IntN(2) {
		r.addSource()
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
			src.emitted = nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		r.end = cancel
		if r.ending == graceful {
			r.end = func() { go r.Stop() }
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

		want := map[int]error{sudden: context.Canceled, failed: errRandom}[r.ending]
		if err != nil && !errors.Is(err, want) {
			t.Errorf("run %d (ending %d): %v, want %v", run, r.ending, err, want)
		}
		if err == nil && r.ending == failed && r.seen.Load() >= r.endAt && !r.takes {
			// With a Take, the item that fails may be one that is not needed
			t.Errorf("run %d: the failure is not reported", run)
		}
		for _, check := range r.leaves {
			check(t, err == nil)
		}
		for _, check := range r.batches {
			check(t)
		}
		if t.Failed() {
			t.Fatalf("run %d (ending %d) failed", run, r.ending)
		}
	}
}
