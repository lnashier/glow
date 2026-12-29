package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"
	"github.com/lnashier/glow/pipe"
)

const (
	maxBatch = 10 // messages in one call
	// SQS takes a message back after 12 hours, no matter how often its lease is extended, and refuses to extend it beyond that. A call
	// takes a moment to get there, so stay a little below
	maxHeld      = 12*time.Hour - 5*time.Second
	leastLease   = 5 * time.Second
	mostLease    = time.Hour
	fifoSuffix   = ".fifo"
	moreReceives = 3 // calls at the same time, in addition to the first one, when there are many messages

	// pollWait is how long SQS waits for messages if there are none. It can be up to 20 seconds, and fewer calls cost less. But the
	// pipeline can't stop meanwhile: if we canceled the call, SQS could have handed out messages that never get here, and they
	// would be hidden until their lease is over.
	pollWait = time.Second
	// mostReceive is how long a call for messages can take when SQS is down. The pipeline can't stop meanwhile either.
	mostReceive = 5 * time.Second
)

// Queue is a queue in Amazon SQS. If it is a FIFO queue, it keeps messages with the same key in one process at a time.
type Queue struct {
	client *sqs.Client
	url    string
	lease  time.Duration
	fifo   bool

	deletes, changes *grouper

	mu        sync.Mutex // held only briefly
	held      map[*message]struct{}
	extending bool
}

var _ pipe.KeyedQueue = (*Queue)(nil) // the compiler tells what is missing

// message is a message that belongs to this process. Its lease is extended until it is given back or deleted.
type message struct {
	receipt  string
	received time.Time // a little earlier than SQS thinks, to be on the safe side, and so is until
	until    time.Time // end of the lease
	group    *group
	taken    context.Context // done when the message doesn't belong to us anymore
	lose     context.CancelFunc

	renewed chan struct{} // closed when the call that extends the lease has returned, nil if there is none
	visible time.Time     // when others can get it, after its release
}

// left returns how long the message can still be hidden, in whole seconds.
func (m *message) left(now time.Time) time.Duration {
	return max(0, m.received.Add(maxHeld).Sub(now).Truncate(time.Second))
}

// group has the messages of one answer with the same key. While they are in progress, SQS delivers no others with that key. In a
// standard queue, each message is a group of its own.
//
// If one of them is given back, SQS can deliver it to another process at once, although this one still works on the others. So all of
// them are given back together, by the last one that is done.
type group struct {
	all      []*message
	open     int        // in progress in the pipeline, or waiting to get there
	released []*message // to be given back
	lost     bool
}

var (
	errLease  = fmt.Errorf("lease must be in whole seconds, between %v and %v", leastLease, mostLease)
	errTaken  = errors.New("the message doesn't belong to this process anymore, and is delivered again")
	errAnswer = errors.New("no answer for the message")
)

// NewQueue returns the queue with the URL. It doesn't connect. When a process crashes, its messages are delivered again after the
// lease. Use 30 seconds or more, so that a slow network doesn't look like a crash.
func NewQueue(client *sqs.Client, url string, lease time.Duration) (*Queue, error) {
	if lease < leastLease || lease > mostLease || lease%time.Second != 0 {
		return nil, fmt.Errorf("%w, not %v", errLease, lease)
	}
	q := &Queue{client: client, url: url, lease: lease, fifo: strings.HasSuffix(url, fifoSuffix), held: make(map[*message]struct{})}
	q.deletes = &grouper{call: q.delete}
	q.changes = &grouper{call: q.change}
	return q, nil
}

// KeepsKeys returns true for FIFO queues.
func (q *Queue) KeepsKeys() bool { return q.fifo }

// Receive asks for messages until ctx is done. While SQS is down, it tries again and again, and writes that to the log. Returning the
// error would end the run, and then everything in progress goes back to its queue. SQS counts that as a delivery, so healthy messages
// would reach MaxDeliveries in a long outage. Other errors, such as a missing permission, are returned.
func (q *Queue) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	delay := pipe.Exponential(100*time.Millisecond, 30*time.Second)
	failures := 0
	for ctx.Err() == nil {
		all, err := q.take(ctx, pollWait)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil // told to stop, which is not an error
		case err != nil && !isTemporary(err):
			return fmt.Errorf("receive from %s: %w", q.url, err)
		case err != nil:
			failures++
			slog.Warn("can't receive messages, trying again", "queue", q.url, "failures", failures, "err", err)
			sleep(ctx, delay(failures))
			continue
		}
		failures = 0
		if len(all) == maxBatch {
			all = append(all, q.takeMore(ctx)...)
		}
		// The next call comes only when the pipeline has all of them, so that this process doesn't keep messages from others
		for i, d := range all {
			if !emit(d) {
				// This message and the ones after it still belong to the queue
				q.refuse(ctx, all[i:])
				return nil
			}
		}
	}
	return nil
}

// isTemporary reports whether the call may succeed later.
func isTemporary(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || retry.IsErrorRetryables(retry.DefaultRetryables).IsErrorRetryable(err) == aws.TrueTernary
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// takeMore makes several calls at the same time, and doesn't wait for messages.
func (q *Queue) takeMore(ctx context.Context) (all []pipe.Delivery[pipe.Message]) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range moreReceives {
		wg.Go(func() {
			more, _ := q.take(ctx, 0) // if there is a reason to worry, the next call has it too
			mu.Lock()
			defer mu.Unlock()
			all = append(all, more...)
		})
	}
	wg.Wait()
	return all
}

func (q *Queue) refuse(ctx context.Context, all []pipe.Delivery[pipe.Message]) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), q.lease/2)
	defer cancel()
	var wg sync.WaitGroup
	for _, d := range all {
		wg.Go(func() { _ = d.Release(ctx, pipe.Redelivery{}) }) // if it fails, the message comes again after its lease
	}
	wg.Wait()
}

// take makes one call.
func (q *Queue) take(ctx context.Context, wait time.Duration) ([]pipe.Delivery[pipe.Message], error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(q.lease/2, mostReceive))
	defer cancel()
	in := &sqs.ReceiveMessageInput{
		QueueUrl:                    &q.url,
		MaxNumberOfMessages:         maxBatch,
		WaitTimeSeconds:             seconds(wait),
		VisibilityTimeout:           seconds(q.lease),
		MessageAttributeNames:       []string{"All"},
		MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameAll},
	}
	if q.fifo {
		// If the answer gets lost, the SDK tries again with the same value, and gets the same messages
		in.ReceiveRequestAttemptId = aws.String(newID())
	}
	begin := time.Now()
	out, err := q.client.ReceiveMessage(ctx, in)
	if err != nil {
		return nil, err
	}

	groups := make(map[string]*group)
	all := make([]pipe.Delivery[pipe.Message], len(out.Messages))
	for i, m := range out.Messages {
		name := aws.ToString(m.ReceiptHandle)
		if q.fifo {
			name = m.Attributes[string(types.MessageSystemAttributeNameMessageGroupId)]
		}
		g := groups[name]
		if g == nil {
			g = &group{}
			groups[name] = g
		}
		h := &message{receipt: aws.ToString(m.ReceiptHandle), received: begin, until: begin.Add(q.lease), group: g}
		h.taken, h.lose = context.WithCancel(context.Background())
		g.all = append(g.all, h)
		g.open++

		item := unpack(m)
		attempt, _ := strconv.Atoi(m.Attributes[string(types.MessageSystemAttributeNameApproximateReceiveCount)])
		all[i] = pipe.Delivery[pipe.Message]{
			Item:    item,
			ID:      item.ID,
			Attempt: attempt,
			Ack:     func(ctx context.Context) error { return q.ack(ctx, h) },
			Release: func(ctx context.Context, r pipe.Redelivery) error { return q.release(ctx, h, r.After) },
			Context: h.taken,
		}
	}
	for _, g := range groups {
		q.hold(g.all)
	}
	return all, nil
}

func (q *Queue) ack(ctx context.Context, m *message) error {
	// The lease is extended until this has returned, as it can take long
	err := q.deletes.do(ctx, m, 0)
	_ = q.finish(ctx, m, false) // that is for others of the group
	return err
}

// release can't tell SQS that the attempt doesn't count, as it counts all of them.
//
// It doesn't wait for the others of the group. They may be waiting for a place in the pipeline that this message still has.
func (q *Queue) release(ctx context.Context, m *message, after time.Duration) error {
	m.visible = time.Now().Add(after)
	return q.finish(ctx, m, true)
}

// finish is called when the pipeline is done with the message. The last one of the group gives back the ones that were released, and
// the result is for that message only.
func (q *Queue) finish(ctx context.Context, m *message, released bool) error {
	q.mu.Lock()
	g := m.group
	if released {
		g.released = append(g.released, m)
	} else {
		delete(q.held, m)
		m.lose() // to clean up, it makes no difference anymore
	}
	if g.open--; g.lost {
		q.mu.Unlock()
		if released {
			return errTaken
		}
		return nil
	}
	if g.open > 0 {
		q.mu.Unlock()
		return nil
	}
	var renewed []chan struct{}
	for _, m := range g.released {
		delete(q.held, m)
		if m.renewed != nil {
			renewed = append(renewed, m.renewed)
		}
	}
	q.mu.Unlock()

	// A call that extends a lease could hide the message again, so it has to return first
	for _, c := range renewed {
		<-c
	}
	var wg sync.WaitGroup
	var result error
	for _, b := range g.released {
		wg.Go(func() {
			after := time.Duration(seconds(max(0, time.Until(b.visible)))) * time.Second
			err := q.changes.do(ctx, b, min(after, b.left(time.Now())))
			b.lose()
			if b == m {
				result = err
			}
		})
	}
	wg.Wait()
	return result
}

// hold extends the leases of the messages until they are done, and that can be long after Receive has returned.
func (q *Queue) hold(all []*message) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, m := range all {
		q.held[m] = struct{}{}
	}
	if !q.extending && len(q.held) > 0 {
		q.extending = true
		go q.extend()
	}
}

// extend runs while there are messages in progress. A call that hangs doesn't hold up the others.
func (q *Queue) extend() {
	calls := make(chan struct{}, 16)
	for {
		time.Sleep(q.lease / 4)
		now := time.Now()
		var batch []*message
		send := func() {
			if len(batch) == 0 {
				return
			}
			all, renewed := batch, make(chan struct{})
			for _, m := range all {
				m.renewed = renewed
			}
			batch = nil
			go func() {
				calls <- struct{}{}
				defer func() { <-calls }()
				q.renew(all, renewed)
			}()
		}

		q.mu.Lock()
		if len(q.held) == 0 {
			q.extending = false
			q.mu.Unlock()
			return
		}
		for m := range q.held {
			if now.After(m.until) {
				q.loseGroup(m.group)
				continue
			}
			if m.renewed == nil && m.left(now) > 0 {
				batch = append(batch, m)
			}
			if len(batch) == maxBatch {
				send()
			}
		}
		send()
		q.mu.Unlock()
	}
}

// renew makes one call that extends leases, up to the end of the 12 hours.
func (q *Queue) renew(all []*message, renewed chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), q.lease/5) // if it hangs, the next one comes soon after
	defer cancel()
	begin := time.Now()
	changes := make([]*change, len(all))
	leases := make([]time.Duration, len(all))
	for i, m := range all {
		leases[i] = min(q.lease, m.left(begin))
		changes[i] = &change{receipt: m.receipt, after: leases[i]}
	}
	errs := q.change(ctx, changes)

	q.mu.Lock()
	defer q.mu.Unlock()
	for i, m := range all {
		m.renewed = nil
		if errs[i] == nil {
			m.until = begin.Add(leases[i])
		} else if _, ok := q.held[m]; ok && errors.Is(errs[i], errTaken) {
			q.loseGroup(m.group)
		}
		// After any other error, there is time for a few more tries
	}
	close(renewed)
}

// loseGroup is called when a message can go to another process. That one gets the key with it, so there is no use in working on the
// others of the group either. The caller must hold the lock.
func (q *Queue) loseGroup(g *group) {
	g.lost = true
	for _, m := range g.all {
		delete(q.held, m)
		m.lose()
	}
}

// change is one message of a call to delete messages, or to change until when they are hidden.
type change struct {
	receipt string
	after   time.Duration
	done    chan error
}

// grouper puts messages that arrive at about the same time into one call.
type grouper struct {
	call func(context.Context, []*change) []error

	mu   sync.Mutex
	open []*change
}

const (
	gatherFor  = 2 * time.Millisecond
	mostChange = 20 * time.Second // for a call with all its tries
)

func (g *grouper) do(ctx context.Context, m *message, after time.Duration) error {
	c := &change{receipt: m.receipt, after: after, done: make(chan error, 1)}
	g.mu.Lock()
	g.open = append(g.open, c)
	if len(g.open) == 1 {
		time.AfterFunc(gatherFor, func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.send()
		})
	}
	if len(g.open) == maxBatch {
		g.send()
	}
	g.mu.Unlock()
	select {
	case err := <-c.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// send makes the call. The caller must hold the lock.
func (g *grouper) send() {
	all := g.open
	g.open = nil
	if len(all) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), mostChange)
		defer cancel()
		for i, err := range g.call(ctx, all) {
			all[i].done <- err
		}
	}()
}

func (q *Queue) delete(ctx context.Context, all []*change) []error {
	entries := make([]types.DeleteMessageBatchRequestEntry, len(all))
	for i, c := range all {
		entries[i] = types.DeleteMessageBatchRequestEntry{Id: entryID(i), ReceiptHandle: &c.receipt}
	}
	out, err := q.client.DeleteMessageBatch(ctx, &sqs.DeleteMessageBatchInput{QueueUrl: &q.url, Entries: entries})
	if err != nil {
		return sameError(err, len(all))
	}
	ids := make([]*string, len(out.Successful))
	for i, s := range out.Successful {
		ids[i] = s.Id
	}
	return answers(len(all), ids, out.Failed)
}

func (q *Queue) change(ctx context.Context, all []*change) []error {
	entries := make([]types.ChangeMessageVisibilityBatchRequestEntry, len(all))
	for i, c := range all {
		entries[i] = types.ChangeMessageVisibilityBatchRequestEntry{Id: entryID(i), ReceiptHandle: &c.receipt, VisibilityTimeout: seconds(c.after)}
	}
	out, err := q.client.ChangeMessageVisibilityBatch(ctx, &sqs.ChangeMessageVisibilityBatchInput{QueueUrl: &q.url, Entries: entries})
	if err != nil {
		return sameError(err, len(all))
	}
	ids := make([]*string, len(out.Successful))
	for i, s := range out.Successful {
		ids[i] = s.Id
	}
	return answers(len(all), ids, out.Failed)
}

// answers returns the error of each message. A call can succeed for some of them and fail for others, and the SDK returns no error then.
func answers(n int, successful []*string, failed []types.BatchResultErrorEntry) []error {
	errs := sameError(errAnswer, n)
	for _, id := range successful {
		if i, err := strconv.Atoi(aws.ToString(id)); err == nil && i >= 0 && i < n {
			errs[i] = nil
		}
	}
	for _, f := range failed {
		if i, err := strconv.Atoi(aws.ToString(f.Id)); err == nil && i >= 0 && i < n {
			errs[i] = &smithy.GenericAPIError{Code: aws.ToString(f.Code), Message: aws.ToString(f.Message)}
			if hasCode(errs[i], "ReceiptHandleIsInvalid", "MessageNotInflight") {
				errs[i] = fmt.Errorf("%w: %w", errTaken, errs[i])
			}
		}
	}
	return errs
}

func sameError(err error, n int) []error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = err
	}
	return errs
}

// hasCode reports whether SQS has returned one of the codes. They can have a prefix, such as com.amazonaws.sqs# or
// AWS.SimpleQueueService.
func hasCode(err error, codes ...string) bool {
	e, ok := errors.AsType[smithy.APIError](err)
	if !ok {
		return false
	}
	for _, c := range codes {
		if strings.HasSuffix(e.ErrorCode(), c) {
			return true
		}
	}
	return false
}

func entryID(i int) *string { return aws.String(strconv.Itoa(i)) }

// seconds rounds up, as SQS knows only whole seconds.
func seconds(d time.Duration) int32 { return int32((d + time.Second - 1) / time.Second) }
