package pipe

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lnashier/glow"
)

// ticket counts the work left for an item of [Consume] and everything made from it. All of these share the ticket of the item.
// A batch has a ticket of its own, which stands for one piece of work of each of its items.
type ticket struct {
	left    atomic.Int64
	flags   atomic.Uint32
	delay   atomic.Pointer[func(int) time.Duration]
	parents []*ticket // tickets of the items in the batch
	owner   *accepted // nil for a batch
}

const (
	finished   uint32 = 1 << iota // a part of the work was done, not only skipped
	givenBack                     // the item has to be delivered again
	itemFailed                    // the item has ended the run
)

// done ends one piece of work.
func (t *ticket) done() {
	if t.left.Add(-1) > 0 {
		return
	}
	if t.owner != nil {
		t.owner.settle()
		return
	}
	for _, up := range t.parents {
		if delay := t.delay.Load(); delay != nil {
			up.delay.CompareAndSwap(nil, delay)
		}
		up.flags.Or(t.flags.Load())
		up.done()
	}
}

func (t *ticket) giveBack(delay func(int) time.Duration) {
	if delay != nil {
		t.delay.CompareAndSwap(nil, &delay)
	}
	t.flags.Or(givenBack)
}

// fail marks the items that have ended the run. They don't get done anymore, so it can't wait for that.
func (t *ticket) fail() {
	t.flags.Or(itemFailed)
	for _, up := range t.parents {
		up.fail()
	}
}

// envelope is an item together with its ticket, on the way between two nodes.
type envelope struct {
	data   any
	ticket *ticket
}

// LogValue makes the log show only the item.
func (e envelope) LogValue() slog.Value {
	return slog.AnyValue(e.data)
}

// open returns the item, and its ticket if it has one.
func open(data any) (any, *ticket) {
	if e, ok := data.(envelope); ok {
		return e.data, e.ticket
	}
	return data, nil
}

// tracked is the context of a node function that gets items from [Consume].
type tracked struct {
	context.Context
	in      *ticket     // of the item, nil if the function reads the items itself
	emitted atomic.Bool // set if something was made from the item
	skipped atomic.Bool // set if the item was not processed because nobody needs it

	// A function that reads the items itself sets the ticket for what it emits next.
	out  *ticket
	used bool
}

type trackedKey struct{}

func (c *tracked) Value(key any) any {
	if key == (trackedKey{}) {
		return c
	}
	return c.Context.Value(key)
}

// trackedOf returns nil if the node doesn't get items from [Consume].
func trackedOf(ctx context.Context) *tracked {
	c, _ := ctx.Value(trackedKey{}).(*tracked)
	return c
}

// skip tells that the current item is not processed because nobody needs it.
func skip(ctx context.Context) {
	if c := trackedOf(ctx); c != nil {
		c.skipped.Store(true)
	}
}

// sendAs calls emit, and uses t for what it emits. The caller must not call it concurrently.
func (c *tracked) sendAs(t *ticket, emit func()) {
	// It counts as work until everything is sent, so that it can't be done too early
	t.left.Store(1)
	c.out, c.used = t, false
	emit()
	c.out = nil
	if !c.used {
		// Middleware has dropped it
		t.flags.Or(finished)
	}
	t.done()
}

// sendBatch is like sendAs, for a batch made from items with these tickets.
func (c *tracked) sendBatch(items []*ticket, emit func()) {
	c.sendAs(&ticket{parents: items}, emit)
}

// track is a middleware that counts the work left for items of [Consume]. It is the outermost one, so the others see only the
// items. Nodes that get none of them run without it.
//
// The work of a node counts from the moment before the item is sent to it. If the run is cut short, the work is not done and
// keeps counting, and that is how [Pipeline.Run] finds the items to release.
func (p *Pipeline) track(node string, next glow.NodeFunc) glow.NodeFunc {
	fan, ok := p.fans[node]
	if !ok {
		return next
	}
	run := p.current
	return func(ctx context.Context, data any, emit func(any)) error {
		if err := run.err(); err != nil {
			return err
		}
		data, in := open(data)
		c := &tracked{Context: ctx, in: in}
		err := next(c, data, func(out any) {
			t := c.in
			if c.out != nil {
				t, c.used = c.out, true
			}
			if t == nil {
				emit(out)
				return
			}
			c.emitted.Store(true)
			t.left.Add(int64(fan))
			emit(envelope{out, t})
		})
		if in == nil {
			return err
		}
		if err != nil {
			if ctx.Err() == nil {
				in.fail()
			}
			if errors.Is(err, glow.ErrNodeGoingAway) {
				return errStepLeft
			}
			return err
		}
		if ctx.Err() != nil {
			// The function may have returned only because of that
			return nil
		}
		if !c.emitted.Load() && !c.skipped.Load() {
			in.flags.Or(finished)
		}
		in.done()
		return nil
	}
}

// run is one run of the pipeline.
type run struct {
	once   sync.Once
	failed chan struct{} // closed when the run has to end because of failure
	reason error
}

func newRun() *run {
	return &run{failed: make(chan struct{})}
}

func (r *run) fail(err error) {
	r.once.Do(func() {
		r.reason = err
		close(r.failed)
	})
}

// err returns why the run has to end, or nil.
func (r *run) err() error {
	select {
	case <-r.failed:
		return r.reason
	default:
		return nil
	}
}
