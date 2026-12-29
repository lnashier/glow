package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// answering is a queue that answers for each message, like most hosted ones.
type answering struct {
	*memqueue.Queue
	answer func(call int, m pipe.Message) error

	mu     sync.Mutex
	calls  [][]string     // IDs of the messages
	stored map[string]int // how many times each message was stored
}

func answer(f func(call int, m pipe.Message) error) *answering {
	return &answering{Queue: memqueue.New(), answer: f, stored: make(map[string]int)}
}

func (q *answering) Publish(ctx context.Context, messages ...pipe.Message) error {
	time.Sleep(time.Second)
	q.mu.Lock()
	defer q.mu.Unlock()
	errs := make([]error, len(messages))
	var ids []string
	for i, m := range messages {
		ids = append(ids, m.ID)
		if errs[i] = q.answer(len(q.calls)+1, m); errs[i] == nil {
			q.stored[m.ID]++
			if err := q.Queue.Publish(ctx, m); err != nil {
				return err
			}
		}
	}
	q.calls = append(q.calls, ids)
	return pipe.NewPublishError(errs)
}

// checkStored fails if a message was stored more than once, and returns how many there are.
func (q *answering) checkStored(t *testing.T) int {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, n := range q.stored {
		if n != 1 {
			t.Errorf("%s was stored %d times", id, n)
		}
	}
	return len(q.stored)
}

func TestPublishError(t *testing.T) {
	errOne := errors.New("one")
	if err := pipe.NewPublishError(nil); err != nil {
		t.Errorf("got %v without errors", err)
	}
	if err := pipe.NewPublishError(make([]error, 3)); err != nil {
		t.Errorf("got %v for nil errors", err)
	}
	err := pipe.NewPublishError([]error{nil, errOne, pipe.ErrQueueFull})
	if !errors.Is(err, errOne) || !errors.Is(err, pipe.ErrQueueFull) {
		t.Errorf("%v hides its reasons", err)
	}
	if got, want := err.Error(), "2 of 3 messages are not stored: one"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := (&pipe.PublishError{}).Error(); got == "" {
		t.Error("an empty error has no text")
	}
}

// throughAnswering runs a pipeline that publishes the numbers from 1 to n, until all of them have come back or a step fails.
func throughAnswering(t *testing.T, source *mail, q pipe.Queue, opt ...pipe.StepOpt) (*pipe.Pipeline, error) {
	t.Helper()
	p := withGrace()
	s, unreadable := pipe.Through(pipe.Consume(p, source), q, pipe.JSON[int](), append(opt, pipe.Key("publish"))...)
	unreadable.Capture(ignore)
	s.Capture(stopAfter(p, source.n, func(context.Context, int) {}))
	return p, p.Run(context.Background())
}

// Every message fails now and then. Together they would almost never get through.
func TestThroughPublishErrorRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errBusy := errors.New("busy")
		source := &mail{n: 900, endless: true}
		q := answer(func(int, pipe.Message) error {
			if rand.IntN(10) == 0 {
				return errBusy
			}
			return nil
		})
		p, err := throughAnswering(t, source, q, pipe.Retry(50, nil))
		if err != nil {
			t.Fatal(err)
		}
		if n := q.checkStored(t); n != source.n {
			t.Errorf("%d messages are stored, want %d", n, source.n)
		}
		if s := p.Stats()[1]; s.Retries == 0 || s.Retries > 50 || s.Failed != 0 {
			t.Errorf("got %+v", s)
		}
		for _, what := range source.log {
			if !strings.HasPrefix(what, "ack") {
				t.Errorf("got %q", what)
			}
		}
	})
}

// A message that fails too often ends the run, and the ones stored with it are done.
func TestThroughPublishErrorGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errBusy := errors.New("busy")
		source := &mail{n: 50, endless: true}
		q := answer(func(_ int, m pipe.Message) error {
			if m.ID == "m33" {
				return errBusy
			}
			return nil
		})
		_, err := throughAnswering(t, source, q, pipe.Retry(2, nil))
		if !errors.Is(err, errBusy) || !strings.Contains(err.Error(), "after 3 attempts") {
			t.Errorf("got %v", err)
		}
		if n := q.checkStored(t); n < 33 {
			t.Errorf("only %d messages are stored", n)
		}
		if last := q.calls[len(q.calls)-1]; !slices.Equal(last, []string{"m33"}) {
			t.Errorf("published %v again", last)
		}
		checkSettled(t, source, q)
	})
}

// checkSettled fails if an item was acknowledged that is not stored, or the other way round.
func checkSettled(t *testing.T, source *mail, q *answering) {
	t.Helper()
	source.mu.Lock()
	defer source.mu.Unlock()
	for _, what := range source.log {
		var how string
		var n int
		if _, err := fmt.Sscan(what, &how, &n); err != nil {
			t.Fatal(err)
		}
		if stored := q.stored[fmt.Sprintf("m%d", n)] > 0; stored != (how == "ack") {
			t.Errorf("got %q, but stored is %t", what, stored)
		}
	}
}

// The queue names the message that it refuses for good. Nobody has to search for it, and the others are not published again.
func TestThroughPublishErrorPermanent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errBad, errBusy := errors.New("too large"), errors.New("busy")
		source := &mail{n: 50, endless: true}
		q := answer(func(_ int, m pipe.Message) error {
			switch m.ID {
			case "m20":
				return errBusy
			case "m33":
				return pipe.Permanent(errBad)
			}
			return nil
		})
		_, err := throughAnswering(t, source, q, pipe.Retry(5, nil))
		if !errors.Is(err, errBad) {
			t.Fatalf("got %v", err)
		}
		q.checkStored(t)
		checkSettled(t, source, q)
		if len(q.calls) != 2 {
			t.Errorf("made %d calls: %v", len(q.calls), q.calls)
		}
		for _, what := range source.log {
			if strings.HasPrefix(what, "release") && (what == "release 33") == strings.HasSuffix(what, "uncounted") {
				t.Errorf("got %q", what)
			}
		}
		if !slices.Contains(source.log, "release 33") {
			t.Errorf("got %v", source.log)
		}
	})
}

// There is room for only some of the messages. The others wait, without using up retries.
func TestThroughPublishErrorFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &mail{n: 100, endless: true}
		room := 0
		last := 0
		q := answer(func(call int, m pipe.Message) error {
			if call != last {
				last, room = call, 7 // each call finds some room
			}
			if room--; room < 0 {
				return fmt.Errorf("try later: %w", pipe.ErrQueueFull)
			}
			return nil
		})
		p, err := throughAnswering(t, source, q)
		if err != nil {
			t.Fatal(err)
		}
		if n := q.checkStored(t); n != source.n {
			t.Errorf("%d messages are stored, want %d", n, source.n)
		}
		if len(q.calls) > 20 {
			t.Errorf("made %d calls", len(q.calls))
		}
		if s := p.Stats()[1]; s.Retries != 0 || s.Failed != 0 {
			t.Errorf("got %+v", s)
		}
	})
}

// The queue has told that there is no room for any of them, so asking again with fewer has no use.
func TestThroughPublishErrorNoRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &mail{n: 9, endless: true}
		q := answer(func(call int, _ pipe.Message) error {
			if call > 1 && call < 10 {
				return pipe.ErrQueueFull
			}
			return nil
		})
		if _, err := throughAnswering(t, source, q); err != nil {
			t.Fatal(err)
		}
		q.checkStored(t)
		if len(q.calls) != 10 {
			t.Errorf("made %d calls", len(q.calls))
		}
		for i, ids := range q.calls[1:] {
			if len(ids) != 8 { // the first call has one, as the others came later
				t.Errorf("call %d has the messages %v", i+2, ids)
			}
		}
	})
}

// An adapter that returns the wrong number of errors must not lose messages.
func TestThroughPublishErrorOfWrongLength(t *testing.T) {
	for name, errs := range map[string]func(int) []error{
		"too few":  func(n int) []error { return append(make([]error, max(0, n-2)), errors.New("busy")) },
		"too many": func(n int) []error { return append(make([]error, n), errors.New("busy")) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &mail{n: 50, endless: true}
				calls := 0
				q := &hooked{Queue: memqueue.New(), publish: func(_ context.Context, m []pipe.Message) error {
					time.Sleep(time.Second)
					if calls++; len(m) > 1 && calls < 4 {
						return pipe.NewPublishError(errs(len(m)))
					}
					return nil
				}}
				if _, err := throughAnswering(t, source, q, pipe.Retry(5, nil)); err != nil {
					t.Fatal(err)
				}
				if len(source.log) != source.n {
					t.Errorf("got %v", source.log)
				}
			})
		})
	}
}

// Items from Read have nobody to be given back to.
func TestThroughPublishErrorOfRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := answer(func(call int, m pipe.Message) error {
			if call%2 == 1 && strings.HasSuffix(string(m.Body), "3") {
				return errors.New("busy")
			}
			return nil
		})
		p := withGrace()
		s, unreadable := pipe.Through(pipe.Read(p, numbers(100)), q, pipe.JSON[int](), pipe.Retry(3, nil))
		unreadable.Capture(ignore)
		s.Capture(stopAfter(p, 100, func(context.Context, int) {}))
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := q.checkStored(t); n != 100 {
			t.Errorf("%d messages are stored, want 100", n)
		}
	})
}

// The run is stopped while some messages wait for room. They go back, and only they.
func TestThroughPublishErrorStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &mail{n: 20, endless: true}
		q := answer(func(_ int, m pipe.Message) error {
			if len(m.ID)%2 == 1 { // m10 to m20
				return pipe.ErrQueueFull
			}
			return nil
		})
		p := withGrace()
		s, unreadable := pipe.Through(pipe.Consume(p, source), q, pipe.JSON[int]())
		unreadable.Capture(ignore)
		s.Capture(ignore)
		time.AfterFunc(10*time.Second, func() { _ = p.Stop() })
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := q.checkStored(t); n != 9 || len(source.log) != 20 {
			t.Errorf("%d messages are stored, and %d settled", n, len(source.log))
		}
		checkSettled(t, source, q)
	})
}
