package pipe

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/lnashier/glow"
)

var (
	// ErrBadMaxDeliveries is returned when [MaxDeliveries] gets a number that is not positive, or items whose deliveries are
	// not counted: from [Read], from a [Batch], or from a [Source] that doesn't set the attempt.
	ErrBadMaxDeliveries = errors.New("bad max deliveries")
	// ErrMaxDeliveries is the error of items that [MaxDeliveries] sets aside.
	ErrMaxDeliveries = errors.New("delivered too many times")
)

// origin tells where an item of [Consume] comes from. Its ID is made only when someone asks for it.
type origin struct {
	*ticket
	root   *accepted // the delivery, nil if there are many of them because the item comes from a batch
	parent *origin   // the item it was made from, nil for the item of the delivery
	step   string    // the step that has made it
	index  int       // its position in what the step has made from the parent
}

func (o *origin) id() string {
	if o.root == nil || o.root.id == "" {
		return ""
	}
	return string(o.appendID(nil))
}

func (o *origin) appendID(b []byte) []byte {
	if o.parent == nil {
		return append(b, o.root.id...)
	}
	b = append(o.parent.appendID(b), '/')
	b = append(append(b, o.step...), '.')
	return strconv.AppendInt(b, int64(o.index), 10)
}

// DeliveryOf returns the ID of the item that a function is processing, and how many times it was delivered. Call it with the
// context of the function.
//
// The ID is the same each time the item is delivered. Use it as the key of an insert, so that repeating it has no effect.
//
// An item made by [Stream.Map] or [TryMap] has an ID of its own, with the key of the step and the position of the item, such as
// order-17/split.0 and order-17/split.1. To keep it the same, a function has to emit the same items in the same order each
// time, and the step needs a [Key], as default keys change with the pipeline. Other steps pass items on with the ID they have,
// and so do the streams of failed items.
//
// The ID is empty and the attempt is zero if the source doesn't set them, if the item comes from [Read], and for a [Batch] and
// everything made from it. Put the ID into the items before the batch if you need it.
func DeliveryOf(ctx context.Context) (id string, attempt int) {
	c := trackedOf(ctx)
	if c == nil || c.in == nil || c.in.root == nil {
		return "", 0
	}
	return c.in.id(), c.in.root.attempt
}

// MaxDeliveries adds a step that sets aside items that were delivered more than n times, so that an item that crashes the
// process doesn't do so forever. It returns the other items, and the ones set aside, with [ErrMaxDeliveries]. Both streams
// must be used.
//
// Use it right after [Consume], before a step that could crash. The source has to count the deliveries.
//
// Items given back with [Stream.Redeliver] count too, unless it has the option [Uncounted].
//
// A crash counts for all items in progress, as nobody can know which one has caused it. So don't set n too low, and store the
// items that were set aside.
//
// MaxDeliveries is a function because Go doesn't allow a method of Stream[T] to return Stream[Failed[T]].
func MaxDeliveries[T any](s Stream[T], n int, opt ...StepOpt) (Stream[T], Stream[Failed[T]]) {
	st := &step{counts: true}
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		if n < 1 {
			return fmt.Errorf("%w: number must be positive", ErrBadMaxDeliveries)
		}
		return addTryNode(s.p, key, m, func(ctx context.Context, in T, emit Emit[outcome[T, T]]) error {
			_, attempt := DeliveryOf(ctx)
			switch {
			case attempt < 1:
				return fmt.Errorf("%w: the source doesn't count deliveries", ErrBadMaxDeliveries)
			case attempt > n:
				m.gaveUp()
				m.emit(0, func() {
					emit(outcome[T, T]{failed: &Failed[T]{Item: in, Err: ErrMaxDeliveries, Attempts: attempt}})
				})
			default:
				m.emit(1, func() { emit(outcome[T, T]{data: []T{in}}) })
			}
			return nil
		}, opt)
	}
	s.p.append("max", st, opt, s.step)
	return split[T, T](s.p, st)
}
