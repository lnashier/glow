package main

import (
	"context"
	"encoding/json"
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
	"github.com/lnashier/glow/pipe/queuetest"
)

const testLease = 8 * time.Second

func newTestQueue(t testing.TB, f *fake) *Queue {
	t.Helper()
	q, err := NewQueue(f.client(), f.url(), testLease)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		clear(q.held) // so that nothing extends the leases that a test has left
	})
	return q
}

// simulated runs a test with simulated time. It waits for everything that is still going on in the end.
func simulated(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { time.Sleep(24 * time.Hour) })
		f(t)
	})
}

// The tests of Glow, with SQS in memory. See server_test.go for the ones with a real server.
func TestFake(t *testing.T) {
	t.Parallel()
	for _, fifo := range []bool{false, true} {
		t.Run(fmt.Sprintf("fifo=%t", fifo), func(t *testing.T) {
			t.Parallel()
			queuetest.Run(t, func(t *testing.T) pipe.Queue { return newTestQueue(t, newFake(fifo)) })
		})
	}
}

func TestFakeKeys(t *testing.T) {
	t.Parallel()
	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
		f := newFake(true)
		return func() pipe.KeyedQueue { return newTestQueue(t, f) }
	})
}

func TestLease(t *testing.T) {
	for _, d := range []time.Duration{0, time.Second, 5500 * time.Millisecond, 2 * time.Hour} {
		if _, err := NewQueue(newFake(false).client(), "q", d); !errors.Is(err, errLease) {
			t.Errorf("%v: got %v", d, err)
		}
	}
	if q := newTestQueue(t, newFake(false)); q.KeepsKeys() {
		t.Error("a standard queue doesn't keep keys")
	}
}

type delivery = pipe.Delivery[pipe.Message]

// get accepts up to n messages.
func get(t *testing.T, q *Queue, n int, d time.Duration) (all []delivery) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	if err := q.Receive(ctx, func(d delivery) bool {
		if len(all) == n || ctx.Err() != nil {
			return false
		}
		all = append(all, d)
		if len(all) == n {
			cancel()
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	return all
}

func messages(n int, key string) []pipe.Message {
	all := make([]pipe.Message, n)
	for i := range all {
		all[i] = pipe.Message{ID: fmt.Sprintf("m%d", i), Key: key, Body: fmt.Append(nil, i)}
	}
	return all
}

func mustPublish(t *testing.T, q *Queue, all ...pipe.Message) {
	t.Helper()
	if err := q.Publish(t.Context(), all...); err != nil {
		t.Fatal(err)
	}
}

// failures returns the errors of Publish by the ID of the message.
func failures(t *testing.T, all []pipe.Message, err error) map[string]error {
	t.Helper()
	e, ok := errors.AsType[*pipe.PublishError](err)
	if !ok || len(e.Errs) != len(all) {
		t.Fatalf("got %v", err)
	}
	failed := map[string]error{}
	for i, err := range e.Errs {
		if err != nil {
			failed[all[i].ID] = err
		}
	}
	return failed
}

func isPermanent(err error) bool {
	return fmt.Sprintf("%T", err) == fmt.Sprintf("%T", pipe.Permanent(errAnswer))
}

func TestPublishFailsForSome(t *testing.T) {
	f := newFake(false)
	f.refuse = func(_ string, e entry) string {
		switch {
		case strings.Contains(e.MessageBody, `"m13"`):
			return "ServiceUnavailable"
		case strings.Contains(e.MessageBody, `"m27"`):
			return "InvalidMessageContents"
		}
		return ""
	}
	all := messages(35, "")
	failed := failures(t, all, newTestQueue(t, f).Publish(t.Context(), all...))
	if len(failed) != 2 || failed["m13"] == nil || isPermanent(failed["m13"]) || !isPermanent(failed["m27"]) {
		t.Errorf("got %v", failed)
	}
	if f.Len() != 33 {
		t.Errorf("%d are stored", f.Len())
	}
}

func TestPublishBadMessages(t *testing.T) {
	f := newFake(false)
	all := []pipe.Message{
		{ID: "good", Body: make([]byte, 700_000)}, {ID: "large", Body: make([]byte, 800_000)}, {ID: "bad\xff"}, {ID: "key", Key: "\xff"},
		{ID: "header", Headers: map[string]string{"a": "\xff"}}, {ID: "name", Headers: map[string]string{"\xff": ""}}, {ID: "good too"},
	}
	failed := failures(t, all, newTestQueue(t, f).Publish(t.Context(), all...))
	if len(failed) != 5 || !errors.Is(failed["large"], errTooLarge) || !errors.Is(failed["bad\xff"], errNotText) {
		t.Errorf("got %v", failed)
	}
	for id, err := range failed {
		if !isPermanent(err) {
			t.Errorf("%q: %v may be tried again", id, err)
		}
	}
	if f.Len() != 2 {
		t.Errorf("%d are stored", f.Len())
	}
}

// Large messages don't fit into one call together.
func TestPublishSplitsBySize(t *testing.T) {
	f := newFake(false)
	all := messages(9, "")
	for i := range all {
		all[i].Body = make([]byte, 250_000) // three of them fit
	}
	mustPublish(t, newTestQueue(t, f), all...)
	if f.count("SendMessageBatch") != 3 || f.Len() != 9 {
		t.Errorf("%d are stored with %d calls", f.Len(), f.count("SendMessageBatch"))
	}
}

// The queue has a lower limit than we know, and refuses the whole call.
func TestPublishLowerLimit(t *testing.T) {
	f := newFake(false)
	f.maxSize = 50_000
	all := messages(10, "")
	all[4].Body = make([]byte, 60_000)
	failed := failures(t, all, newTestQueue(t, f).Publish(t.Context(), all...))
	if len(failed) != 1 || !isPermanent(failed["m4"]) || f.Len() != 9 {
		t.Errorf("%d are stored, got %v", f.Len(), failed)
	}
}

func TestPublishWhenDown(t *testing.T) {
	for name, tc := range map[string]struct {
		status, most int
		code         string
	}{
		"no answer":     {500, 3 * maxPublishes, "InternalError"}, // the SDK tries three times
		"not permitted": {403, maxPublishes, "AccessDeniedException"},
	} {
		t.Run(name, func(t *testing.T) {
			simulated(t, func(t *testing.T) {
				f := newFake(false)
				f.before = func(string, request) (int, string) { time.Sleep(100 * time.Millisecond); return tc.status, tc.code }
				all := messages(1000, "")
				begin := time.Now()
				failed := failures(t, all, newTestQueue(t, f).Publish(t.Context(), all...))
				if len(failed) != 1000 || isPermanent(failed["m0"]) || isPermanent(failed["m999"]) {
					t.Errorf("%d have failed, the last one with %v", len(failed), failed["m999"])
				}
				if n := f.count("SendMessageBatch"); n > tc.most {
					t.Errorf("made %d calls", n)
				}
				if took := time.Since(begin); took > time.Minute {
					t.Errorf("took %v", took)
				}
			})
		})
	}
}

// An ID and a key with the same text must not be in one group.
func TestGroups(t *testing.T) {
	f := newFake(true)
	mustPublish(t, newTestQueue(t, f), pipe.Message{ID: "a17"}, pipe.Message{ID: "x", Key: "a17"}, pipe.Message{ID: "y", Key: "a17"}, pipe.Message{ID: "z"})
	if a, x, y, z := f.messages[0].group, f.messages[1].group, f.messages[2].group, f.messages[3].group; a == x || a == z || x != y || len(a) > 128 {
		t.Errorf("got the groups %q, %q, %q and %q", a, x, y, z)
	}
}

// Other programs know nothing about the format of this one.
func TestForeignMessages(t *testing.T) {
	f := newFake(true)
	q := newTestQueue(t, f)
	mark := json.RawMessage(`{"glow": {"DataType": "String", "StringValue": "1"}}`)
	f.messages = []*fakeMessage{
		{id: "s3", body: `{"id": "not ours", "body": "AAAA"}`, group: "g", attributes: json.RawMessage(`{"trace": {"DataType": "String", "StringValue": "t1"}, "n": {"DataType": "Binary", "BinaryValue": "AAAA"}}`)},
		{id: "broken", body: `{"id": "b`, group: "h", attributes: mark},
		{id: "empty", body: `{}`, group: "i", attributes: mark},
	}
	mustPublish(t, q, pipe.Message{ID: "ours", Body: []byte("ours")})
	got := map[string]pipe.Message{}
	for _, d := range get(t, q, 4, 5*time.Second) {
		got[d.ID] = d.Item
		if d.ID != d.Item.ID {
			t.Errorf("got the IDs %q and %q", d.ID, d.Item.ID)
		}
	}
	if m := got["s3"]; string(m.Body) != f.messages[0].body || m.Key != "g" || len(m.Headers) != 1 || m.Headers["trace"] != "t1" {
		t.Errorf("got %+v", m)
	}
	if string(got["broken"].Body) != `{"id": "b` || string(got["empty"].Body) != "{}" || string(got["ours"].Body) != "ours" {
		t.Errorf("got %v", got)
	}
}

// The answer with the messages gets lost. The next try gets the same ones, and nobody has to wait for the lease.
func TestLostAnswer(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(true)
		q := newTestQueue(t, f)
		mustPublish(t, q, messages(3, "k")...)
		first := true
		f.after = func(action string) error {
			if action == "ReceiveMessage" && first {
				first = false
				return errors.New("connection reset")
			}
			return nil
		}
		begin := time.Now()
		if got := get(t, q, 3, time.Minute); len(got) != 3 || got[0].Attempt != 1 {
			t.Errorf("got %v", got)
		}
		if took := time.Since(begin); took > testLease/2 {
			t.Errorf("took %v", took)
		}
	})
}

// While SQS is down, Receive goes on to try, and stops when it is told to.
func TestReceiveWhenDown(t *testing.T) {
	for name, before := range map[string]func() (int, string){
		"hangs":     func() (int, string) { time.Sleep(time.Hour); return 0, "" },
		"fails":     func() (int, string) { return 503, "ServiceUnavailable" },
		"throttled": func() (int, string) { return 400, "ThrottlingException" },
	} {
		t.Run(name, func(t *testing.T) {
			simulated(t, func(t *testing.T) {
				f := newFake(false)
				q := newTestQueue(t, f)
				mustPublish(t, q, messages(1, "")...)
				var down atomic.Bool
				down.Store(true)
				f.before = func(string, request) (int, string) {
					if down.Load() {
						return before()
					}
					return 0, ""
				}
				begin := time.Now()
				time.AfterFunc(10*time.Minute, func() { down.Store(false) })
				if got := get(t, q, 1, time.Hour); len(got) != 1 || time.Since(begin) > 11*time.Minute {
					t.Errorf("got %d messages after %v", len(got), time.Since(begin))
				}
				if n := f.count("ReceiveMessage"); n > 200 {
					t.Errorf("made %d calls", n)
				}

				begin = time.Now()
				down.Store(true) // again
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				if err := q.Receive(ctx, func(delivery) bool { return true }); err != nil || time.Since(begin) > time.Minute+mostReceive {
					t.Errorf("got %v after %v", err, time.Since(begin))
				}
			})
		})
	}
}

// Trying again doesn't help here.
func TestReceiveNotPermitted(t *testing.T) {
	simulated(t, func(t *testing.T) {
		for _, code := range []string{"AccessDeniedException", "QueueDoesNotExist"} {
			f := newFake(false)
			f.before = func(string, request) (int, string) { return 400, code }
			begin := time.Now()
			if err := newTestQueue(t, f).Receive(t.Context(), func(delivery) bool { return true }); !hasCode(err, code) || time.Since(begin) > time.Second {
				t.Errorf("%s: got %v after %v", code, err, time.Since(begin))
			}
		}
	})
}

// While the pipeline is busy, the messages are for others.
func TestLeavesMessagesToOthers(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(false)
		q := newTestQueue(t, f)
		mustPublish(t, q, messages(500, "")...)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_ = q.Receive(ctx, func(delivery) bool { <-ctx.Done(); return false })
		most := 0
		for _, m := range f.messages {
			most += m.count
		}
		if most != maxBatch*(1+moreReceives) {
			t.Errorf("%d messages were taken from the others", most)
		}
		if got := get(t, q, 500, time.Minute); len(got) != 500 { // it has given all of them back
			t.Errorf("got %d messages", len(got))
		}
	})
}

// The messages of a key come back only when none of them is in progress, and not before their time.
func TestReleaseWaitsForGroup(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(true)
		a, b := newTestQueue(t, f), newTestQueue(t, f)
		mustPublish(t, a, messages(4, "k")...)
		got := get(t, a, 4, time.Minute)
		begin := time.Now()
		if err := errors.Join(got[0].Release(t.Context(), pipe.Redelivery{}), got[1].Release(t.Context(), pipe.Redelivery{After: 40 * time.Second})); err != nil {
			t.Error(err)
		}
		if time.Since(begin) > 0 {
			t.Error("Release has waited for the others")
		}
		if early := get(t, b, 4, 3*testLease); len(early) > 0 {
			t.Errorf("another process has got %s", early[0].ID)
		}
		if err := errors.Join(got[3].Ack(t.Context()), got[2].Ack(t.Context())); err != nil {
			t.Error(err)
		}
		if next := get(t, b, 1, 5*time.Second); len(next) != 1 || next[0].ID != "m0" {
			t.Fatalf("got %v", next)
		} else if err := next[0].Ack(t.Context()); err != nil {
			t.Error(err)
		}
		if next := get(t, b, 1, time.Minute); len(next) != 1 || next[0].ID != "m1" {
			t.Errorf("got %v", next)
		} else if after := time.Since(begin); after < 40*time.Second || after > 43*time.Second {
			t.Errorf("came again after %v", after)
		}
	})
}

// The last delete of the group is slow. The others must not go to another process before it is done.
func TestReleaseWaitsForDelete(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(true)
		a, b := newTestQueue(t, f), newTestQueue(t, f)
		mustPublish(t, a, messages(2, "k")...)
		got := get(t, a, 2, time.Minute)
		f.change(func() {
			f.before = func(action string, _ request) (int, string) {
				if action == "DeleteMessageBatch" {
					time.Sleep(2 * testLease)
				}
				return 0, ""
			}
		})
		_ = got[0].Release(t.Context(), pipe.Redelivery{})
		var acked atomic.Bool
		go func() {
			if err := got[1].Ack(context.Background()); err != nil {
				t.Error(err)
			}
			acked.Store(true)
		}()
		next := get(t, b, 1, time.Minute)
		if len(next) != 1 || next[0].ID != "m0" || !acked.Load() {
			t.Errorf("got %v, and that the other one is done is %t", next, acked.Load())
		}
	})
}

// A call that extends the lease is slow, and must not hide a message again that was released meanwhile.
func TestReleaseWaitsForExtension(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(false)
		q := newTestQueue(t, f)
		mustPublish(t, q, messages(1, "")...)
		d := get(t, q, 1, time.Minute)[0]
		f.change(func() {
			f.before = func(action string, in request) (int, string) {
				if action == "ChangeMessageVisibilityBatch" && in.Entries[0].VisibilityTimeout == int(testLease/time.Second) {
					time.Sleep(testLease / 8)
				}
				return 0, ""
			}
		})
		time.Sleep(testLease/4 + testLease/16) // the call is on its way
		if err := d.Release(t.Context(), pipe.Redelivery{After: 2 * time.Second}); err != nil {
			t.Error(err)
		}
		begin := time.Now()
		if again := get(t, q, 1, time.Minute); len(again) != 1 || time.Since(begin) > 3*time.Second {
			t.Errorf("came again after %v", time.Since(begin))
		}
	})
}

// Calls that extend the lease of one message hang two times out of three. That is not enough to lose it, or any other.
func TestExtensionHangs(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(false)
		a, b := newTestQueue(t, f), newTestQueue(t, f)
		mustPublish(t, a, messages(30, "")...)
		got := get(t, a, 30, time.Minute)
		var tries atomic.Int64
		f.change(func() {
			f.before = func(action string, in request) (int, string) {
				if action == "ChangeMessageVisibilityBatch" && slices.ContainsFunc(in.Entries, func(e entry) bool { return e.ReceiptHandle == "receipt-7" }) && tries.Add(1)%3 > 0 {
					time.Sleep(time.Hour)
				}
				return 0, ""
			}
		})
		if early := get(t, b, 1, 10*testLease); len(early) > 0 {
			t.Errorf("another process has got %s", early[0].ID)
		}
		for _, d := range got {
			if d.Context.Err() != nil {
				t.Errorf("%s is lost", d.ID)
			}
			_ = d.Ack(t.Context())
		}
	})
}

// SQS can't be reached for longer than the lease. The process has to assume that others have the messages.
func TestCutOff(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(true)
		a, b := newTestQueue(t, f), newTestQueue(t, f)
		mustPublish(t, a, messages(3, "k")...)
		got := get(t, a, 3, time.Minute)
		_ = got[0].Release(t.Context(), pipe.Redelivery{})
		begin := time.Now()
		f.change(func() {
			f.before = func(action string, _ request) (int, string) {
				if action == "ChangeMessageVisibilityBatch" {
					return 503, "ServiceUnavailable"
				}
				return 0, ""
			}
		})
		<-got[1].Context.Done()
		<-got[2].Context.Done()
		if took := time.Since(begin); took < testLease/2 || took > testLease*3/2 {
			t.Errorf("lost after %v", took)
		}
		if again := get(t, b, 3, time.Minute); len(again) != 3 {
			t.Errorf("another process has got %d messages", len(again))
		}
		if err := got[1].Release(t.Context(), pipe.Redelivery{}); !errors.Is(err, errTaken) {
			t.Errorf("a late release returns %v", err)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if len(a.held) > 0 {
			t.Errorf("%d messages are still held", len(a.held))
		}
	})
}

// One message of a key goes to another process, and the key with it.
func TestGroupIsLostTogether(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(true)
		q := newTestQueue(t, f)
		mustPublish(t, q, append(messages(3, "k"), pipe.Message{ID: "other", Key: "o"})...)
		got := get(t, q, 4, time.Minute)
		f.change(func() { f.messages[1].receipt = "of somebody else" })
		time.Sleep(testLease / 2)
		for i, d := range got {
			if lost := d.Context.Err() != nil; lost != (i < 3) {
				t.Errorf("%s: lost is %t", d.ID, lost)
			}
			if d.ID == "other" {
				if err := d.Ack(t.Context()); err != nil {
					t.Error(err)
				}
			}
		}
	})
}

// SQS counts 12 hours for each delivery, and refuses to go beyond.
func TestTwelveHours(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(false)
		q := newTestQueue(t, f)
		mustPublish(t, q, messages(2, "")...)
		begin := time.Now()
		got := get(t, q, 2, time.Minute)
		time.Sleep(maxHeld - 10*time.Second)
		if err := got[0].Release(t.Context(), pipe.Redelivery{After: time.Hour}); err != nil {
			t.Errorf("release with a delay that is too long returns %v", err)
		}
		<-got[1].Context.Done()
		if after := time.Since(begin); after < maxHeld-2*time.Second || after > maxHeld+testLease/4 {
			t.Errorf("lost after %v", after)
		}
		if n := f.count("ChangeMessageVisibilityBatch"); n > int(4*maxHeld/testLease)+2 {
			t.Errorf("made %d calls", n)
		}
	})
}

// Acks that come at about the same time go into few calls, and each one gets its own answer.
func TestAcksAreGrouped(t *testing.T) {
	simulated(t, func(t *testing.T) {
		f := newFake(false)
		q := newTestQueue(t, f)
		mustPublish(t, q, messages(100, "")...)
		got := get(t, q, 100, time.Minute)
		f.change(func() {
			f.refuse = func(action string, e entry) string {
				if action == "DeleteMessageBatch" && strings.HasSuffix(e.ReceiptHandle, "7") {
					return "InternalError"
				}
				return ""
			}
		})
		var failed atomic.Int64
		var wg sync.WaitGroup
		for _, d := range got {
			wg.Go(func() {
				if d.Ack(t.Context()) != nil {
					failed.Add(1)
				}
			})
		}
		wg.Wait()
		if failed.Load() != 10 || f.Len() != 10 {
			t.Errorf("%d acks have failed, and %d messages are left", failed.Load(), f.Len())
		}
		if n := f.count("DeleteMessageBatch"); n > 12 || f.most["DeleteMessageBatch"] > maxBatch {
			t.Errorf("made %d calls with up to %d messages", n, f.most["DeleteMessageBatch"])
		}
	})
}

// The pipeline gives everything back, again and again, with less room than there are messages of a key. Or a step fails. Neither
// may hang, and nothing may be lost.
func TestPipelineGivesBack(t *testing.T) {
	errDown := errors.New("database is down")
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("fails=%t", fails), func(t *testing.T) {
			simulated(t, func(t *testing.T) {
				f := newFake(true)
				q := newTestQueue(t, f)
				all := messages(40, "")
				for i := range all {
					all[i].Key = fmt.Sprint(i % 3)
				}
				mustPublish(t, q, all...)
				p := pipe.New()
				unstored := pipe.TryCapture(pipe.Consume(p, q, pipe.MaxInFlight(4)), func(context.Context, pipe.Message) error {
					time.Sleep(10 * time.Millisecond)
					return errDown
				}, pipe.Replicas(2))
				if fails {
					unstored.Capture(func(context.Context, pipe.Failed[pipe.Message]) error { return errDown })
				} else {
					unstored.Redeliver(nil)
					time.AfterFunc(time.Minute, func() { _ = p.Stop() })
				}
				if err := p.Run(t.Context()); fails != errors.Is(err, errDown) {
					t.Errorf("got %v", err)
				}
				s := p.Stats()[0]
				if s.InFlight > 0 || s.Lost > 0 || s.AckFailed > 0 || !fails && s.Out < 1000 {
					t.Errorf("got %+v", s)
				}
				ctx, cancel := context.WithTimeout(t.Context(), testLease/2) // nobody has to wait for the end of a lease
				defer cancel()
				_ = newTestQueue(t, f).Receive(ctx, func(d delivery) bool { return d.Ack(t.Context()) == nil })
				if f.Len() > 0 {
					t.Errorf("%d of %d messages didn't come again", f.Len(), len(all))
				}
			})
		})
	}
}

// Calls fail and answers get lost all the time, and the runs of three processes end in different ways. Everything has to be stored,
// and no key may be in two processes, unless its lease was lost.
func TestRandom(t *testing.T) {
	const items = 300
	for seed := range 20 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			simulated(t, func(t *testing.T) {
				f := newFake(true)
				f.before = func(string, request) (int, string) {
					time.Sleep(time.Duration(rand.IntN(50)) * time.Millisecond)
					if rand.IntN(20) == 0 {
						return 500, "InternalError"
					}
					return 0, ""
				}
				f.after = func(string) error {
					if rand.IntN(50) == 0 {
						return errors.New("connection reset")
					}
					return nil
				}
				f.refuse = func(string, entry) string {
					if rand.IntN(30) == 0 {
						return "InternalError"
					}
					return ""
				}
				all := messages(items, "")
				for i := range all {
					all[i].Key = fmt.Sprint(i % 15)
				}
				p := pipe.New()
				pipe.Read(p, func(_ context.Context, emit pipe.Emit[pipe.Message]) error {
					for _, m := range all {
						emit(m)
					}
					return nil
				}).Capture(func(ctx context.Context, m pipe.Message) error { return newTestQueue(t, f).Publish(ctx, m) }, pipe.Replicas(20), pipe.Retry(20, nil))
				if err := p.Run(t.Context()); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				stored := map[string]bool{}
				holder := map[string]int{}
				working := map[string]int{}
				process := func(id int) {
					q := newTestQueue(t, f)
					p := pipe.New(glow.StopGracetime(time.Duration(rand.IntN(2)) * 10 * time.Second))
					time.AfterFunc(time.Duration(rand.IntN(3000))*time.Millisecond, func() { _ = p.Stop() })
					pipe.TryCapture(pipe.Consume(p, q, pipe.MaxInFlight(1+rand.IntN(30))), func(ctx context.Context, m pipe.Message) error {
						mu.Lock()
						if working[m.Key] > 0 && holder[m.Key] != id {
							t.Errorf("key %s is in the processes %d and %d", m.Key, holder[m.Key], id)
						}
						holder[m.Key] = id
						working[m.Key]++
						mu.Unlock()
						time.Sleep(time.Duration(rand.IntN(100)) * time.Millisecond)
						mu.Lock()
						defer mu.Unlock()
						working[m.Key]--
						if ctx.Err() != nil || rand.IntN(5) == 0 {
							return errors.New("later")
						}
						stored[m.ID] = true
						return nil
					}, pipe.Replicas(1+rand.IntN(5))).Redeliver(func(int) time.Duration { return time.Duration(rand.IntN(2)) * time.Second })
					_ = p.Run(t.Context())
					if n := p.Stats()[0].InFlight; n > 0 {
						t.Errorf("%d messages are in progress after the run", n)
					}
				}
				var wg sync.WaitGroup
				var ids atomic.Int64
				begin := time.Now()
				for range 3 {
					wg.Go(func() {
						for f.Len() > 0 && time.Since(begin) < time.Hour {
							process(int(ids.Add(1)))
						}
					})
				}
				wg.Wait()
				if len(stored) != items {
					t.Errorf("%d of %d are stored after %v, %d are in the queue", len(stored), items, time.Since(begin), f.Len())
				}
			})
		})
	}
}

func TestConnect(t *testing.T) {
	t.Setenv("SQS_ENDPOINT", "")
	if c, err := connect(t.Context()); c != nil || !errors.Is(err, errNoEndpoint) {
		t.Errorf("got %v", err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "real")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "real")
	t.Setenv("SQS_ENDPOINT", "http://localhost:1")
	c, err := connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if o := c.Options(); *o.BaseEndpoint != "http://localhost:1" {
		t.Errorf("calls go to %s", *o.BaseEndpoint)
	} else if key, err := o.Credentials.Retrieve(t.Context()); err != nil || slices.Contains([]string{key.AccessKeyID, key.SecretAccessKey}, "real") {
		t.Errorf("the real credentials are used, err %v", err)
	}
}
