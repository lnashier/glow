package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/queuetest"
)

func TestAdapter(t *testing.T) {
	queuetest.Run(t, func(*testing.T) pipe.Queue { return &Adapter{&Service{}} })
}

// The error of Publish names the message that is not stored.
func TestTooLarge(t *testing.T) {
	a := &Adapter{&Service{}}
	messages := make([]pipe.Message, 25)
	messages[17].Body = make([]byte, maxSize+1)
	err := a.Publish(t.Context(), messages...)
	e, ok := errors.AsType[*pipe.PublishError](err)
	if !ok || len(e.Errs) != len(messages) {
		t.Fatalf("got %v", err)
	}
	for i, err := range e.Errs {
		if errors.Is(err, errTooLarge) != (i == 17) {
			t.Errorf("message %d: got %v", i, err)
		}
	}
	if n := a.service.Len(); n != 24 {
		t.Errorf("%d messages are stored, want 24", n)
	}
}

// The service gives the message to somebody else while a step is working on it.
func TestTakenBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &Service{}
		a := &Adapter{service}
		if err := a.Publish(t.Context(), pipe.Message{ID: "1"}); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(3*leaseFor, func() {
			service.mu.Lock()
			service.messages[0].hidden = time.Time{}
			service.mu.Unlock()
			if got := service.lease(1, time.Hour); len(got) != 1 {
				t.Errorf("got %v", got)
			}
		})

		p := pipe.New()
		begin := time.Now()
		pipe.Consume(p, a, pipe.Key("in")).Capture(func(ctx context.Context, _ pipe.Message) error {
			select {
			case <-ctx.Done():
				go func() { _ = p.Stop() }()
			case <-time.After(time.Hour):
				t.Error("the step goes on with a message that belongs to somebody else")
			}
			return ctx.Err()
		})
		if err := p.Run(t.Context()); err != nil {
			t.Error(err)
		}
		if took := time.Since(begin); took < 3*leaseFor || took > 4*leaseFor {
			t.Errorf("took %s", took)
		}
		if s := p.Stats()[0]; s.Lost != 1 {
			t.Errorf("got %+v", s)
		}
	})
}
