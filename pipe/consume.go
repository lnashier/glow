package pipe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/typed"
)

var (
	// ErrLateEmit is returned by [Pipeline.Run] when a function has emitted an item after it returned without an error, and
	// its input comes from [Consume]. The item is lost, and its delivery may already be acknowledged.
	ErrLateEmit = errors.New("item emitted after the function has returned")

	errStepLeft    = errors.New("step can't leave with glow.ErrNodeGoingAway, because items from Consume would be lost")
	errLostContext = errors.New("middleware must pass on the context it gets")
)

const (
	// defaultInFlight is how many items of Consume are in progress unless MaxInFlight is set.
	defaultInFlight = 1000
	// defaultAckTimeout is how long Run waits for Ack and Release unless AckTimeout is set.
	defaultAckTimeout = 5 * time.Second
	// maxReturned is for how many items a step remembers how often they were given back uncounted.
	maxReturned = 100_000
)

// Source delivers items that have to be acknowledged, such as messages of a queue. Use it with [Consume].
type Source[T any] interface {
	// Receive emits items until ctx is done, or there are no more. If emit returns false, the item was not accepted and
	// still belongs to the source. Glow calls Receive once in every run, or once for each replica.
	//
	// An accepted item is in progress until its Ack or Release is called, and that can be after Receive has returned. Keep
	// connections open until then, and extend the timeout of the item if the queue has one.
	Receive(ctx context.Context, emit func(Delivery[T]) bool) error
}

// Delivery is an item from a [Source].
//
// Glow calls either Ack or Release, once, for every item it has accepted, before [Pipeline.Run] returns. Calls can be
// concurrent, and must return when their context is done. A nil function is not called. Release is needed for
// [Stream.Redeliver]. Without it, items that are not done are forgotten.
type Delivery[T any] struct {
	Item    T
	ID      string // the same each time the item is delivered
	Attempt int    // 1 for the first delivery, 0 if the source doesn't know

	// Ack tells that the item, and everything made from it, is done.
	Ack func(ctx context.Context) error
	// Release tells that the item is not done, and has to be delivered again.
	Release func(ctx context.Context, r Redelivery) error

	// Context is done when the source has taken the item back, for example because another process has it now. It is optional.
	//
	// Glow stops working on the item then: steps skip it, and the context of a function that is working on it is done. After
	// that, Release is called as for any other item. Ack is called instead if everything was done already. Either call may
	// fail, that is not counted as a failure.
	//
	// It saves work, but it is not a lock. A process can lose an item without knowing it, so changes still have to be safe to
	// repeat.
	Context context.Context
}

// Redelivery tells how an item should be delivered again.
type Redelivery struct {
	After     time.Duration // how long to wait, a source that can't wait may ignore it
	Uncounted bool          // the item is not to blame, so the attempt should not count if the source can do that
}

// Consume is like [Read], for a source that has to know when an item is done. An item is acknowledged only after everything
// made from it is done, so none is lost when the process crashes. An item can be processed more than once.
//
// An item is done when no step has work left for it: it was captured, or a step has dropped it, like [Stream.Filter] or a
// [Stream.Map] that emits nothing. It is delivered again if
//   - it has reached [Stream.Redeliver],
//   - only a [Stream.Take] that has enough was left to receive it,
//   - its [Source] has taken it back, see [Delivery],
//   - or the run ends before the item is done.
//
// [Stream.Collect] and [Stream.Count] acknowledge an item when they receive it. Their results are lost in a crash.
//
// Steps after Consume follow stricter rules, as items could get lost or stuck otherwise. A [Batch] needs a time limit. The run
// ends with [ErrLateEmit] when a function emits after it has returned without an error, and with an error when a function
// returns [glow.ErrNodeGoingAway].
func Consume[T any](p *Pipeline, source Source[T], opt ...StepOpt) Stream[T] {
	s := consume(p, source, opt)
	if source == nil {
		p.reject(s.step, fmt.Errorf("%w: a source is needed", ErrBadOption))
	}
	return s
}

func consume[T any](p *Pipeline, source Source[T], opt []StepOpt) Stream[T] {
	st := &step{consume: true, inFlight: defaultInFlight, ackTimeout: defaultAckTimeout, returned: make(map[string]int)}
	st.queue, _ = source.(Queue)
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		var zero T
		_, messages := any(zero).(Message)
		_, err := typed.AddSource(p.net, key, func(ctx context.Context, emit Emit[T]) error {
			c := trackedOf(ctx)
			if c == nil {
				return errLostContext
			}
			run, in := m.runNow(), st.intake.Load()
			m.set(busy)
			defer m.set(idle)

			// Receive can still be waiting for a step to take an item, so don't wait until it returns
			defer context.AfterFunc(ctx, run.stop)()
			receiveCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				select {
				case <-m.enough():
				case <-run.failed:
				case <-receiveCtx.Done():
				}
				cancel()
			}()

			turn := make(chan struct{}, 1) // one item at a time, because c.out belongs to it
			send := func(d Delivery[T]) bool {
				if d.Release == nil && st.needsRelease {
					run.fail(&glow.NodeError{Node: st.key, Err: fmt.Errorf("%w: Redeliver needs a source that sets Release", ErrBadOption)})
					return false
				}
				select {
				case turn <- struct{}{}:
				case <-receiveCtx.Done():
					return false
				}
				defer func() { <-turn }()

				a := in.accept(receiveCtx, &accepted{id: d.ID, attempt: d.Attempt, ack: d.Ack, release: d.Release, ticket: ticket{taken: d.Context}})
				if a == nil {
					return false
				}
				if messages {
					a.headers = any(d.Item).(Message).Headers
				}
				c.sendAs(&a.origin, func() { emit(d.Item) })
				return true
			}

			call := m.begin()
			call.refuses = true
			err := source.Receive(receiveCtx, func(d Delivery[T]) (ok bool) {
				return m.emitFrom(call, func() { ok = send(d) }) && ok
			})
			m.end(ctx, call, err)
			if late := run.err(); late != nil {
				return late
			}
			if m.unneeded() {
				// It was told to stop, that is not a failure
				return nil
			}
			return err
		}, opt...)
		return err
	}
	return Stream[T]{p, p.append("consume", st, opt)}
}

// MaxInFlight sets how many items of [Consume] can be in progress at the same time, 1000 by default. The replicas share the
// limit. An item counts until its Ack or Release has returned.
//
// If it is lower than the size of a [Batch], batches are sent when their time is up, before they are full. A function that
// holds back items on its own can wait forever for more.
func MaxInFlight(n int) StepOpt {
	return func(s *step) {
		s.inFlightSet = true
		s.inFlight = n
	}
}

// AckTimeout sets how long [Pipeline.Run] waits for calls of Ack and Release of a [Source] after everything else has ended, 5
// seconds by default. Then the context of these calls is done. It is an option of [Consume] and [Through].
func AckTimeout(d time.Duration) StepOpt {
	return func(s *step) {
		s.ackTimeoutSet = true
		s.ackTimeout = d
	}
}

// Uncounted is an option of [Stream.Redeliver]. It tells the source that the item is not to blame, so that the delivery doesn't
// count for [MaxDeliveries]. Use it when a service is down, as healthy items would be set aside after a while otherwise. Don't use
// it when the item itself may be the reason, as it could come back forever.
//
// The delay still grows: this process remembers how often it has given an item back. Some sources count every delivery, whatever
// they are told. Use a large number for MaxDeliveries then.
func Uncounted() StepOpt {
	return func(s *step) {
		s.uncounted = true
	}
}

// Redeliver adds a step that gives items back to the [Source], to be delivered again after delay(attempt). A nil delay means at
// once. See [Exponential] for a growing delay. It ends the stream.
//
// Use it for failures that may pass, such as a database that is down:
//
//	failed := pipe.TryCapture(orders, store)
//	failed.Redeliver(pipe.Exponential(time.Second, time.Minute), pipe.Uncounted())
//
// Without [Uncounted], the delivery counts for [MaxDeliveries].
//
// The whole item is delivered again, so branches that were done with it process it again. A batch gives back all of its items.
func (s Stream[T]) Redeliver(delay func(attempt int) time.Duration, opt ...StepOpt) {
	st := &step{terminal: true, redeliver: true}
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		return addSink(s.p, key, m, func(ctx context.Context, _ T) error {
			c := trackedOf(ctx)
			if c == nil || c.in == nil {
				return errLostContext
			}
			c.in.giveBack(delay, !st.uncounted)
			return nil
		}, opt)
	}
	s.p.append("redeliver", st, opt, s.step)
}

// intake keeps the items of a Consume step that are in progress in one run.
type intake struct {
	step   *step
	ctx    context.Context // for Ack and Release, it stays valid after the run was stopped
	cancel context.CancelFunc
	slots  chan struct{}
	calls  sync.WaitGroup

	mu     sync.Mutex // held only briefly
	open   map[*accepted]struct{}
	closed bool
}

// accepted is an item in progress.
type accepted struct {
	ticket  ticket
	origin  origin
	intake  *intake
	since   time.Duration // when it was accepted
	settled bool          // set when Ack or Release is about to be called, guarded by the intake
	id      string
	headers map[string]string // of the message, nil if the item is not one
	attempt int
	ack     func(context.Context) error
	release func(context.Context, Redelivery) error
}

func newIntake(ctx context.Context, s *step) *intake {
	in := &intake{step: s, slots: make(chan struct{}, s.inFlight), open: make(map[*accepted]struct{})}
	in.ctx, in.cancel = context.WithCancel(context.WithoutCancel(ctx))
	return in
}

// accept waits until there is room for the item, and returns it. It returns nil if ctx is done first.
func (in *intake) accept(ctx context.Context, a *accepted) *accepted {
	if ctx.Err() != nil {
		return nil
	}
	select {
	case in.slots <- struct{}{}:
	case <-ctx.Done():
		return nil
	}
	a.intake, a.since = in, clock()
	a.ticket.owner = a
	a.origin = origin{ticket: &a.ticket, root: a}

	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		return nil
	}
	in.open[a] = struct{}{}
	return a
}

// settle is called when no work is left for the item.
func (a *accepted) settle() {
	in := a.intake
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		// The run has ended meanwhile, and the item was released
		return
	}
	a.settled = true
	in.calls.Go(a.tell)
}

// tell calls Ack or Release. It has a goroutine of its own, so that a slow source doesn't block the steps.
func (a *accepted) tell() {
	defer a.intake.remove(a)
	// Look at it before the call, as the source may use the same context to clean up
	gone, acked := a.ticket.gone(), false
	var err error
	switch flags := a.ticket.flags.Load(); {
	case a.ticket.left.Load() > 0:
		// The run has ended before the item was done
		err = a.giveUp(Redelivery{Uncounted: flags&itemFailed == 0})
	case flags&takenBack != 0:
		err = a.giveUp(Redelivery{Uncounted: true})
	case flags&givenBack != 0:
		r := Redelivery{Uncounted: flags&countIt == 0}
		times := max(1, a.attempt)
		if r.Uncounted {
			times += a.intake.step.returnedAgain(a.id)
		}
		if delay := a.ticket.delay.Load(); delay != nil {
			r.After = max(0, (*delay)(times))
		}
		err = a.giveUp(r)
	case flags&cutShort != 0:
		err = a.giveUp(Redelivery{Uncounted: true})
	case flags&finished != 0:
		a.intake.step.forget(a.id)
		if a.ack != nil {
			err = a.ack(a.intake.ctx)
		}
		acked = err == nil
	default:
		// All of the work was skipped
		err = a.giveUp(Redelivery{Uncounted: true})
	}
	switch {
	case gone && !acked:
		a.intake.step.lost.Add(1)
	case err != nil:
		a.intake.step.ackFailed.Add(1)
	}
}

func (a *accepted) giveUp(r Redelivery) error {
	if a.release == nil {
		return nil
	}
	return a.release(a.intake.ctx, r)
}

// returnedAgain returns how often the item was given back uncounted before, and counts this time. The numbers are kept for the next
// run. If there are too many, they start from zero again, which only makes delays shorter.
func (s *step) returnedAgain(id string) int {
	if id == "" {
		return 0
	}
	s.returnedMu.Lock()
	defer s.returnedMu.Unlock()
	if len(s.returned) >= maxReturned {
		clear(s.returned)
	}
	n := s.returned[id]
	s.returned[id]++
	return n
}

func (s *step) forget(id string) {
	s.returnedMu.Lock()
	defer s.returnedMu.Unlock()
	delete(s.returned, id)
}

// close releases the items that are still in progress. It must be called after all nodes have ended.
func (in *intake) close() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.closed = true
	for a := range in.open {
		if !a.settled {
			a.settled = true
			in.calls.Go(a.tell)
		}
	}
}

// remove makes room for another item.
func (in *intake) remove(a *accepted) {
	in.mu.Lock()
	delete(in.open, a)
	in.mu.Unlock()
	<-in.slots
}

// progress returns the number of items in progress, and for how long the oldest one has been.
func (in *intake) progress() (int, time.Duration) {
	in.mu.Lock()
	defer in.mu.Unlock()
	now := clock()
	var oldest time.Duration
	for a := range in.open {
		oldest = max(oldest, now-a.since)
	}
	return len(in.open), oldest
}

// settleAll ends the run for the source of every Consume step, and waits for Ack and Release.
func settleAll(steps []*step) {
	var intakes []*intake
	for _, s := range steps {
		if in := s.intake.Load(); in != nil {
			in.close()
			intakes = append(intakes, in)
		}
	}
	for _, in := range intakes {
		defer time.AfterFunc(in.step.ackTimeout, in.cancel).Stop()
	}
	for _, in := range intakes {
		in.calls.Wait()
		in.cancel()
	}
}

// checkTracking finds out which steps get items from Consume, and checks the rules for them.
func (p *Pipeline) checkTracking() {
	plain := make(map[*step]bool)   // steps that get items from Read
	batched := make(map[*step]bool) // steps that get batches, or items made from them
	var queues []Queue
	for _, s := range p.steps {
		if s.queue != nil {
			if slices.ContainsFunc(queues, func(q Queue) bool { return sameQueue(q, s.queue) }) {
				p.errs = append(p.errs, fmt.Errorf("%s: %w", s.key, ErrQueueReused))
			}
			queues = append(queues, s.queue)
		}
		s.tracked = s.consume
		plain[s] = !s.consume && len(s.upstream) == 0
		for _, up := range s.upstream {
			s.tracked = s.tracked || up.tracked
			plain[s] = plain[s] || plain[up]
			batched[s] = batched[s] || batched[up] || up.batches
		}
		if s.redeliver && plain[s] {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: Redeliver is not for items from Read", s.key, ErrBadOption))
		}
		if s.redeliver {
			needRelease(s)
		}
		if s.counts && (plain[s] || batched[s]) {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: MaxDeliveries is not for items from Read or a batch", s.key, ErrBadOption))
		}
		if s.endless && s.tracked {
			p.errs = append(p.errs, fmt.Errorf("%s: %w: a batch needs a time limit after Consume, or items could wait forever", s.key, ErrBadOption))
		}
	}
}

// needRelease marks the Consume steps whose items get to the step.
func needRelease(s *step) {
	s.needsRelease = true
	for _, up := range s.upstream {
		if !up.needsRelease {
			needRelease(up)
		}
	}
}
