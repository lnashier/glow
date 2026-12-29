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

	// taken is done when the source has taken the item back, or all the items of the batch. It is nil if that can't happen.
	taken context.Context
	stop  func() // ends watching the items of the batch, nil if nothing is watched
}

const (
	finished   uint32 = 1 << iota // a part of the work was done, not only skipped
	givenBack                     // the item has to be delivered again
	itemFailed                    // the item has ended the run
	cutShort                      // a part of the work was given up because the run is stopping
	countIt                       // the item may be to blame for being given back
	takenBack                     // a part of the work was given up because the source has taken the item back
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
	if t.stop != nil {
		t.stop()
	}
	for _, up := range t.parents {
		if delay := t.delay.Load(); delay != nil {
			up.delay.CompareAndSwap(nil, delay)
		}
		up.flags.Or(t.flags.Load())
		up.done()
	}
}

// gone reports whether the source has taken the item back, so that working on it has no use anymore.
func (t *ticket) gone() bool {
	return t.taken != nil && t.taken.Err() != nil
}

// lose ends one piece of work of an item that is gone.
func (t *ticket) lose() {
	t.flags.Or(takenBack)
	t.done()
}

// newBatchTicket returns the ticket of a batch. The batch is gone when all of its items are.
func newBatchTicket(items []*ticket) *ticket {
	t := &ticket{parents: items}
	for _, up := range items {
		if up.taken == nil {
			return t
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	var left atomic.Int64
	left.Store(int64(len(items)))
	stops := make([]func() bool, len(items))
	for i, up := range items {
		stops[i] = context.AfterFunc(up.taken, func() {
			if left.Add(-1) == 0 {
				cancel()
			}
		})
	}
	t.taken = ctx
	t.stop = func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
	return t
}

func (t *ticket) giveBack(delay func(int) time.Duration, counts bool) {
	if delay != nil {
		t.delay.CompareAndSwap(nil, &delay)
	}
	if counts {
		t.flags.Or(countIt)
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

// envelope is an item together with its origin, on the way between two nodes.
type envelope struct {
	data   any
	origin *origin
}

// LogValue makes the log show only the item.
func (e envelope) LogValue() slog.Value {
	return slog.AnyValue(e.data)
}

// open returns the item, and its origin if it comes from [Consume].
func open(data any) (any, *origin) {
	if e, ok := data.(envelope); ok {
		return e.data, e.origin
	}
	return data, nil
}

// tracked is the context of a node function that gets items from [Consume].
type tracked struct {
	context.Context
	in      *origin      // of the item, nil if the function reads the items itself
	emitted atomic.Int64 // number of items made from the item
	skipped atomic.Bool  // set if the item was not processed because nobody needs it

	// A function that reads the items itself sets the origin of what it emits next.
	out  *origin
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

// sendAs calls emit, and uses o for what it emits. The caller must not call it concurrently.
func (c *tracked) sendAs(o *origin, emit func()) {
	// It counts as work until everything is sent, so that it can't be done too early
	o.left.Store(1)
	c.out, c.used = o, false
	emit()
	c.out = nil
	if !c.used {
		// Middleware has dropped it
		o.flags.Or(finished)
	}
	o.done()
}

// sendBatch is like sendAs, for a batch made from items with these tickets.
func (c *tracked) sendBatch(items []*ticket, emit func()) {
	c.sendAs(&origin{ticket: newBatchTicket(items)}, emit)
}

// hop tells what happens to the items emitted by a node.
type hop struct {
	fan   int    // number of nodes that receive each item
	makes string // key of the step if the items are new ones, empty if it only passes them on
}

// track is a middleware that counts the work left for items of [Consume]. It is the outermost one, so the others see only the
// items. Nodes that get none of them run without it.
//
// The work of a node counts from the moment before the item is sent to it. If the run is cut short, the work is not done and
// keeps counting, and that is how [Pipeline.Run] finds the items to release.
//
// If the source takes an item back, the work is given up. The context of the function is done then, but not the one of the node, so
// that tells it apart from the end of the run.
func (p *Pipeline) track(node string, next glow.NodeFunc) glow.NodeFunc {
	if p.idle[node] {
		return func(context.Context, any, func(any)) error { return nil }
	}
	h, ok := p.hops[node]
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
		if in != nil && in.taken != nil {
			if in.gone() {
				in.lose()
				return nil
			}
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(in.taken, cancel)()
			c.Context = callCtx
		}
		err := next(c, data, func(out any) {
			o := c.in
			if c.out != nil {
				o, c.used = c.out, true
			}
			if o == nil {
				emit(out)
				return
			}
			if o.gone() {
				return
			}
			n := c.emitted.Add(1)
			if h.makes != "" && o.root != nil {
				o = &origin{ticket: o.ticket, root: o.root, parent: o, step: h.makes, index: int(n - 1)}
			}
			o.left.Add(int64(h.fan))
			emit(envelope{out, o})
		})
		if in == nil {
			return err
		}
		if in.gone() && ctx.Err() == nil && !isFatal(err) && !errors.Is(err, glow.ErrNodeGoingAway) {
			in.lose()
			return nil
		}
		if err != nil {
			if ctx.Err() == nil && !isFatal(err) {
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
		if c.emitted.Load() == 0 && !c.skipped.Load() {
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

	stopOnce sync.Once
	stopped  chan struct{} // closed when a Consume step was told to stop
}

func newRun() *run {
	return &run{failed: make(chan struct{}), stopped: make(chan struct{})}
}

func (r *run) fail(err error) {
	r.once.Do(func() {
		r.reason = err
		close(r.failed)
	})
}

func (r *run) stop() {
	r.stopOnce.Do(func() { close(r.stopped) })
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
