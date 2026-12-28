package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

func put(t *testing.T, q pipe.Queue, messages ...pipe.Message) {
	t.Helper()
	if err := q.Publish(context.Background(), messages...); err != nil {
		t.Fatal(err)
	}
}

func TestHeadersOf(t *testing.T) {
	queue := memqueue.New()
	put(t, queue, pipe.Message{ID: "1", Headers: map[string]string{"trace": "t1", "glow-version": "7"}, Body: []byte("1")})
	p := withGrace()
	var mu sync.Mutex
	got := make(map[string]string)
	see := func(ctx context.Context, where string) {
		mu.Lock()
		defer mu.Unlock()
		headers := pipe.HeadersOf(ctx)
		got[where] = fmt.Sprint(headers)
		if headers != nil {
			headers["trace"] = "changed" // it is a copy
		}
	}
	numbers, bad := pipe.Decode(pipe.Consume(p, queue), pipe.JSON[int]())
	bad.Capture(ignore)
	made := numbers.Map(func(ctx context.Context, n int, emit pipe.Emit[int]) error {
		see(ctx, "map")
		emit(n)
		return nil
	})
	stop := stopAfter(p, 2, func(context.Context, string) {})
	made.Capture(func(ctx context.Context, _ int) error {
		see(ctx, "capture")
		mu.Lock()
		defer mu.Unlock()
		return stop(ctx, "")
	})
	pipe.Batch(made, 1, time.Second).Capture(func(ctx context.Context, _ []int) error {
		see(ctx, "batch")
		mu.Lock()
		defer mu.Unlock()
		return stop(ctx, "")
	})
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"map": "map[trace:t1]", "capture": "map[trace:t1]", "batch": "map[]"}; !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if h := pipe.HeadersOf(context.Background()); h == nil || len(h) > 0 {
		t.Errorf("got %v outside of a pipeline", h)
	}
}

// A trace is followed through two queues, and middleware sees it on the way.
func TestTraceThroughQueues(t *testing.T) {
	first, second, third := memqueue.New(), memqueue.New(), memqueue.New()
	put(t, first, pipe.Message{ID: "m", Headers: map[string]string{"trace": "t1", "hops": "0"}, Body: []byte("5")})

	var mu sync.Mutex
	traced := make(map[string]string)
	p := pipe.New(glow.StopGracetime(time.Minute), glow.Middleware(func(node string, next glow.NodeFunc) glow.NodeFunc {
		return func(ctx context.Context, data any, emit func(any)) error {
			if trace := pipe.HeadersOf(ctx)["trace"]; trace != "" {
				mu.Lock()
				traced[node] = trace + " " + pipe.HeadersOf(ctx)["hops"]
				mu.Unlock()
			}
			return next(ctx, data, emit)
		}
	}))
	hop := pipe.Headers(func(ctx context.Context) map[string]string {
		id, _ := pipe.DeliveryOf(ctx)
		return map[string]string{"hops": pipe.HeadersOf(ctx)["hops"] + "+", "from": id}
	})
	json := pipe.JSON[int]()
	s, bad := pipe.Decode(pipe.Consume(p, first), json)
	bad.Capture(ignore)
	s, bad = pipe.Through(s.Map(same, pipe.Key("a")), second, json, hop)
	bad.Capture(ignore)
	s, bad = pipe.Through(s.Map(same, pipe.Key("b")), third, json, hop)
	bad.Capture(ignore)
	var headers map[string]string
	s.Capture(stopAfter(p, 1, func(ctx context.Context, _ int) { headers = pipe.HeadersOf(ctx) }), pipe.Key("c"))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"trace": "t1", "hops": "0++", "from": "m/a.0/b.0"}; !maps.Equal(headers, want) {
		t.Errorf("got %v, want %v", headers, want)
	}
	for node, want := range map[string]string{"a": "t1 0", "b": "t1 0+", "c": "t1 0++"} {
		if traced[node] != want {
			t.Errorf("middleware has seen %q at %s, want %q", traced[node], node, want)
		}
	}
}

func TestHeadersOfRead(t *testing.T) {
	p, queue := withGrace(), memqueue.New()
	s, bad := pipe.Through(pipe.Read(p, numbers(1)), queue, pipe.JSON[int](), pipe.Headers(func(context.Context) map[string]string {
		return map[string]string{"a": "b"}
	}))
	bad.Capture(ignore)
	var got map[string]string
	s.Capture(stopAfter(p, 1, func(ctx context.Context, _ int) { got = pipe.HeadersOf(ctx) }))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, map[string]string{"a": "b"}) {
		t.Errorf("got %v", got)
	}
}

func TestNewMessage(t *testing.T) {
	in, out := memqueue.New(), memqueue.New()
	put(t, in, pipe.Message{ID: "m", Headers: map[string]string{"trace": "t1"}, Body: []byte("5")})
	p := withGrace()
	codec := pipe.Versions(pipe.JSON[int](), "2")
	s, bad := pipe.Decode(pipe.Consume(p, in), codec)
	bad.Capture(ignore)
	messages := s.Map(func(ctx context.Context, n int, emit pipe.Emit[pipe.Message]) error {
		m, err := pipe.NewMessage(ctx, codec, n+1)
		emit(m)
		return err
	})
	pipe.Batch(messages, 10, time.Millisecond).Capture(func(ctx context.Context, batch []pipe.Message) error {
		defer func() { go func() { _ = p.Stop() }() }()
		return out.Publish(ctx, batch...)
	})
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	_ = out.Receive(ctx, func(d pipe.Delivery[pipe.Message]) bool {
		defer cancel()
		m := d.Item
		if m.ID != "m" || string(m.Body) != "6" || !maps.Equal(m.Headers, map[string]string{"trace": "t1", "glow-version": "2"}) {
			t.Errorf("got %+v", m)
		}
		return true
	})
	// It also works outside of a pipeline
	if m, err := pipe.NewMessage(ctx, pipe.JSON[int](), 1); err != nil || m.ID != "" || m.Headers == nil || len(m.Headers) > 0 {
		t.Errorf("got %+v and %v", m, err)
	}
	if _, err := pipe.NewMessage(ctx, badCodec{}, 1); !errors.Is(err, errEncode) {
		t.Errorf("got %v", err)
	}
}

// Two versions of a program read from the same queue and publish to it. The old one must neither reject what the new one
// writes, nor lose its new field.
func TestVersionsTogether(t *testing.T) {
	type orderV1 struct{ ID string }
	type orderV2 struct{ ID, Customer string }
	const each = 100
	queue := memqueue.New()
	ctx := context.Background()
	for i := range each {
		old, err := pipe.NewMessage(ctx, pipe.Versions(pipe.JSON[orderV1](), "1"), orderV1{fmt.Sprintf("old%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		new, err := pipe.NewMessage(ctx, pipe.Versions(pipe.JSON[orderV2](), "2", "1"), orderV2{fmt.Sprintf("new%d", i), "Ann"})
		if err != nil {
			t.Fatal(err)
		}
		put(t, queue, old, new, pipe.Message{Body: fmt.Appendf(nil, `{"ID": "none%d"}`, i)})
	}

	var mu sync.Mutex
	got := make(map[string]string) // customer by ID
	var pipelines []*pipe.Pipeline
	done := func(id, customer string) {
		mu.Lock()
		defer mu.Unlock()
		got[id] = customer
		if len(got) == 3*each {
			for _, p := range pipelines {
				go func() { _ = p.Stop() }()
			}
		}
	}
	add := func(p *pipe.Pipeline, unreadable pipe.Stream[pipe.Failed[pipe.Message]]) {
		tooNew := func(f pipe.Failed[pipe.Message]) bool { return errors.Is(f.Err, pipe.ErrVersion) }
		unreadable.Filter(tooNew).Redeliver(func(int) time.Duration { return time.Millisecond })
		unreadable.Filter(func(f pipe.Failed[pipe.Message]) bool { return !tooNew(f) }).Capture(func(_ context.Context, f pipe.Failed[pipe.Message]) error {
			t.Errorf("rejected %s: %v", f.Item.Body, f.Err)
			return nil
		})
		pipelines = append(pipelines, p)
	}
	p := withGrace()
	v1, unreadable := pipe.Decode(pipe.Consume(p, queue, pipe.MaxInFlight(5)), pipe.Versions(pipe.JSON[orderV1](), "1"))
	v1.Capture(func(_ context.Context, o orderV1) error { done(o.ID, "unknown to v1"); return nil })
	add(p, unreadable)
	p = withGrace()
	v2, unreadable := pipe.Decode(pipe.Consume(p, queue, pipe.MaxInFlight(5)), pipe.Versions(pipe.JSON[orderV2](), "2", "1"))
	v2.Capture(func(_ context.Context, o orderV2) error {
		time.Sleep(time.Millisecond)
		done(o.ID, o.Customer)
		return nil
	})
	add(p, unreadable)

	var wg sync.WaitGroup
	for _, p := range pipelines {
		wg.Go(func() {
			if err := p.Run(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(got) != 3*each {
		t.Errorf("got %d orders, want %d", len(got), 3*each)
	}
	for id, customer := range got {
		if strings.HasPrefix(id, "new") && customer != "Ann" {
			t.Errorf("%s has customer %q", id, customer)
		}
	}
	if queue.Len() != 0 {
		t.Errorf("%d messages are left", queue.Len())
	}
}

func TestVersionsThrough(t *testing.T) {
	p, queue := withGrace(), memqueue.New()
	put(t, queue, pipe.Message{Headers: map[string]string{"glow-version": "3"}, Body: []byte("0")})
	s, unreadable := pipe.Through(pipe.Read(p, numbers(1)), queue, pipe.Versions(pipe.JSON[int](), "2", "1"))
	var mu sync.Mutex
	var got []string
	stop := stopAfter(p, 2, func(_ context.Context, what string) { got = append(got, what) })
	s.Capture(func(ctx context.Context, n int) error {
		mu.Lock()
		defer mu.Unlock()
		return stop(ctx, "ok")
	})
	unreadable.Capture(func(ctx context.Context, f pipe.Failed[pipe.Message]) error {
		mu.Lock()
		defer mu.Unlock()
		return stop(ctx, f.Err.Error())
	})
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"ok", `unknown version: "3"`}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMessageErrors(t *testing.T) {
	headers := func(h map[string]string) pipe.StepOpt {
		return pipe.Headers(func(context.Context) map[string]string { return h })
	}
	through := func(c pipe.Codec[int], opt ...pipe.StepOpt) func(*pipe.Pipeline) {
		return func(p *pipe.Pipeline) {
			ok, bad := pipe.Through(pipe.Read(p, numbers(1)), memqueue.New(), c, opt...)
			ok.Capture(ignore)
			bad.Capture(ignore)
		}
	}
	for name, tc := range map[string]struct {
		build func(p *pipe.Pipeline)
		want  error
	}{
		"reserved name": {through(pipe.JSON[int](), headers(map[string]string{"glow-version": "1"})), pipe.ErrBadHeaders},
		"no function":   {through(pipe.JSON[int](), pipe.Headers(nil)), pipe.ErrBadHeaders},
		"other step": {func(p *pipe.Pipeline) {
			pipe.Read(p, numbers(1)).Map(same, headers(nil)).Capture(ignore)
		}, pipe.ErrBadHeaders},
		"empty version":         {through(pipe.Versions(pipe.JSON[int](), "")), pipe.ErrBadVersions},
		"empty version to read": {through(pipe.Versions(pipe.JSON[int](), "1", "")), pipe.ErrBadVersions},
		"no codec":              {through(pipe.Versions[int](nil, "1")), glow.ErrNodeFunctionMissing},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			tc.build(p)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := p.Run(ctx); !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
}
