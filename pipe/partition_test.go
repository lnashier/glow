package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// plain is a queue that knows nothing about keys.
type plain struct{ pipe.Queue }

// unkeyed is a queue that could keep keys together, but is not configured to do so.
type unkeyed struct{ *memqueue.Queue }

func (unkeyed) KeepsKeys() bool { return false }

func parity(n int) string {
	switch {
	case n == 0:
		return ""
	case n%2 == 0:
		return "even"
	default:
		return "odd"
	}
}

func TestPartitionBySetsKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := withGrace()
		queue := memqueue.New()
		seen := make(map[string]string)
		h := &hooked{Queue: queue, publish: func(_ context.Context, messages []pipe.Message) error {
			for _, m := range messages {
				seen[string(m.Body)] = m.Key
			}
			return nil
		}}
		saved, bad := pipe.Through(pipe.Read(p, numbers(10)), h, pipe.JSON[int](), pipe.PartitionBy(parity))
		bad.Capture(ignore)
		batches := 0
		pipe.BatchBy(saved, parity, 5, time.Second).Capture(stopAfter(p, 3, func(_ context.Context, b pipe.KeyBatch[string, int]) {
			batches++
		}))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 10 || batches != 3 {
			t.Errorf("got %d messages and %d batches, want 10 and 3", len(seen), batches)
		}
		for body, key := range seen {
			var n int
			if _, err := fmt.Sscan(body, &n); err != nil || key != parity(n) {
				t.Errorf("message %s has key %q", body, key)
			}
		}
	})
}

// The key doesn't come from the message that the item was made from.
func TestNoPartitionNoKey(t *testing.T) {
	first, second := memqueue.New(), memqueue.New()
	if err := first.Publish(context.Background(), pipe.Message{ID: "1", Key: "old", Body: []byte("1")}); err != nil {
		t.Fatal(err)
	}
	p := withGrace()
	key := "none"
	h := &hooked{Queue: second, publish: func(_ context.Context, messages []pipe.Message) error {
		key = messages[0].Key
		return nil
	}}
	items, bad := pipe.Decode(pipe.Consume(p, first), pipe.JSON[int]())
	bad.Capture(ignore)
	saved, bad := pipe.Through(items, h, pipe.JSON[int]())
	bad.Capture(ignore)
	saved.Capture(stopAfter(p, 1, func(context.Context, int) {}))
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if key != "" {
		t.Errorf("got key %q", key)
	}
}

func TestBadPartition(t *testing.T) {
	through := func(queue pipe.Queue, opt pipe.StepOpt) func(*pipe.Pipeline) {
		return func(p *pipe.Pipeline) {
			s, bad := pipe.Through(pipe.Read(p, numbers(1)), queue, pipe.JSON[int](), opt, pipe.Key("save"))
			bad.Capture(ignore)
			s.Capture(ignore)
		}
	}
	for name, tc := range map[string]struct {
		build func(*pipe.Pipeline)
		want  string
	}{
		"plain queue":  {through(plain{memqueue.New()}, pipe.PartitionBy(parity)), "save: bad option: PartitionBy needs a queue"},
		"not keyed":    {through(unkeyed{memqueue.New()}, pipe.PartitionBy(parity)), "needs a queue"},
		"nil function": {through(memqueue.New(), pipe.PartitionBy[int](nil)), "PartitionBy needs a function"},
		"other type":   {through(memqueue.New(), pipe.PartitionBy(strings.ToUpper)), "PartitionBy got a func(string) string, want a func(int) string"},
		"other step": {func(p *pipe.Pipeline) {
			pipe.Read(p, numbers(1)).Capture(ignore, pipe.PartitionBy(parity))
		}, "only for Through"},
	} {
		t.Run(name, func(t *testing.T) {
			p := pipe.New()
			tc.build(p)
			err := p.Run(context.Background())
			if !errors.Is(err, pipe.ErrBadOption) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
	// Without PartitionBy, any queue will do
	p := withGrace()
	s, bad := pipe.Through(pipe.Read(p, numbers(1)), plain{memqueue.New()}, pipe.JSON[int]())
	bad.Capture(ignore)
	s.Capture(stopAfter(p, 1, func(context.Context, int) {}))
	if err := p.Run(context.Background()); err != nil {
		t.Error(err)
	}
}
