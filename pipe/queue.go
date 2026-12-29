package pipe

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/lnashier/glow"
)

var (
	// ErrQueueFull is returned by [Queue.Publish] when there is no room for the messages now, but may be later.
	ErrQueueFull = errors.New("queue is full")
	// ErrQueueReused is returned when a pipeline reads from the same [Queue] more than once. The steps would take the messages
	// from each other.
	ErrQueueReused = errors.New("queue is used more than once")
)

// Queue keeps messages until they are acknowledged. Read them with [Consume] and [Decode], or put a queue in the middle of a
// pipeline with [Through].
//
// Package [github.com/lnashier/glow/pipe/diskqueue] has a queue on the local disk, and package
// [github.com/lnashier/glow/pipe/memqueue] one in memory, for tests. To write your own, see docs/queues.md, and use package
// [github.com/lnashier/glow/pipe/queuetest] to test it. The interface may still change before v1.0.
type Queue interface {
	// Publish returns nil when all the messages are safe. If it returns an error, some of them may be stored anyway. Publish
	// them again with the same IDs then. A queue that knows which ones are not stored should return a [PublishError], so that
	// only these are published again.
	//
	// If there is no room now, but may be later, return [ErrQueueFull]. If a message can never be stored, for example because
	// it is too large, mark the error with [Permanent]. Then the attempt counts for that message, see [MaxDeliveries].
	//
	// It must be safe for concurrent use, and must not keep the body or the headers.
	Publish(ctx context.Context, messages ...Message) error

	Source[Message]
}

// PublishError is returned by [Queue.Publish] when some of the messages are not stored. It is for queues that answer for each
// message, as most hosted ones do. Make one with [NewPublishError].
//
// [Through] acknowledges the items whose messages are safe, and goes on with the others only. It looks at the error of each
// message: [ErrQueueFull] waits for room, [Permanent] ends the run and counts the attempt for that item only, and
// [Retry] repeats the others.
type PublishError struct {
	// Errs has one error for each message, in the order they were given to Publish. It is nil if the message is safe.
	Errs []error
}

// NewPublishError returns a [PublishError], or nil if all the errors are nil. There must be one for each message, otherwise nobody
// can tell which ones are safe, and all of them are published again.
func NewPublishError(errs []error) error {
	if !slices.ContainsFunc(errs, func(err error) bool { return err != nil }) {
		return nil
	}
	return &PublishError{errs}
}

// Error returns how many messages are not stored, and the first reason.
func (e *PublishError) Error() string {
	failed := e.Unwrap()
	if len(failed) == 0 {
		return "no message has failed"
	}
	return fmt.Sprintf("%d of %d messages are not stored: %v", len(failed), len(e.Errs), failed[0])
}

// Unwrap returns the errors that are not nil.
func (e *PublishError) Unwrap() []error {
	return slices.DeleteFunc(slices.Clone(e.Errs), func(err error) bool { return err == nil })
}

// Message is what a [Queue] stores.
type Message struct {
	// ID identifies the item, and is the ID of its [Delivery]. If it is empty, the queue sets one that is never used again, not
	// even after a restart. Messages with the same ID are copies. A queue doesn't have to remove them.
	ID      string
	Key     string            // groups messages that belong together, optional, see [KeyedQueue]
	Headers map[string]string // anything else, such as a trace, optional. Names that start with glow- are reserved
	Body    []byte
}

// Codec turns items into the body of a [Message] and back. It must be safe for concurrent use.
type Codec[T any] interface {
	Encode(item T) ([]byte, error)
	Decode(body []byte) (T, error)
}

// JSON returns a codec that uses [encoding/json]. Fields that are not exported are lost.
func JSON[T any]() Codec[T] {
	return jsonCodec[T]{}
}

type jsonCodec[T any] struct{}

func (jsonCodec[T]) Encode(item T) ([]byte, error) {
	return json.Marshal(item)
}

func (jsonCodec[T]) Decode(body []byte) (item T, err error) {
	err = json.Unmarshal(body, &item)
	return item, err
}

// Decode adds a step that turns messages back into items. It returns the items, and the messages that can't be decoded. Both
// streams must be used. Items keep the ID of their message, see [DeliveryOf].
//
//	fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, queue), 10)
//	orders, unreadable := pipe.Decode(fresh, pipe.JSON[Order]())
//
// Decode is a function because Go doesn't allow a method of Stream[Message] only.
func Decode[T any](s Stream[Message], codec Codec[T], opt ...StepOpt) (Stream[T], Stream[Failed[Message]]) {
	ok, failed := decode(s, codec, opt)
	if codec == nil {
		s.p.reject(ok.step.upstream[0], errNoCodec)
	}
	return ok, failed
}

var errNoCodec = fmt.Errorf("%w: a codec is needed", ErrBadOption)

func decode[T any](s Stream[Message], codec Codec[T], opt []StepOpt) (Stream[T], Stream[Failed[Message]]) {
	var f func(context.Context, Message, Emit[T]) error
	if codec != nil {
		f = func(_ context.Context, m Message, emit Emit[T]) error {
			if v, ok := codec.(versions); ok {
				if err := v.check(m); err != nil {
					return Permanent(err)
				}
			}
			item, err := codec.Decode(m.Body)
			if err != nil {
				return Permanent(fmt.Errorf("decode message: %w", err))
			}
			emit(item)
			return nil
		}
	}
	ok, failed := TryMap(s, f, opt...)
	if err := checkVersions(codec); err != nil {
		s.p.reject(ok.step.upstream[0], err)
	}
	ok.step.makes = "" // it is the same item in another form
	return ok, failed
}

// Through saves the items in a queue, and goes on with what the queue delivers. Use it after an expensive step, so that a crash
// doesn't repeat that step:
//
//	transcripts, unreadable := pipe.Through(audio.Map(transcribe), queue, pipe.JSON[Transcript]())
//
// It returns the items, and the messages that can't be decoded. Both streams must be used. An item that comes from [Consume] is
// acknowledged once it is in the queue. It keeps its ID, so copies made by a crash at the wrong moment have the same one. Items
// without an ID get a random one, and so do their copies. That includes items made from a [Batch], so recognize them by their data.
// The headers of the message that an item comes from are passed on, see [Headers].
//
// The run doesn't end by itself, because more messages could come. When it is stopped, messages that are not processed yet stay
// in the queue for the next run. [Stream.Collect] and [Stream.Count] cover only the current run.
//
// Each Through needs a queue of its own. Use [PartitionBy] to keep items that belong together in one process.
//
// If the queue is full, Through waits. When the run is stopped meanwhile, items that come from [Consume] go back to their
// source. Other errors of [Queue.Publish] end the run, unless [Retry] is used.
//
// Through adds three steps. Options are for the first one, which publishes the items, with these exceptions: [MaxInFlight],
// [AckTimeout] and [Part] are for the one that receives messages, and [Replicas] is for the ones that publish and
// decode. The [Key] of the others is the key of the first one with -receive and -decode at the end.
func Through[T any](s Stream[T], queue Queue, codec Codec[T], opt ...StepOpt) (Stream[T], Stream[Failed[Message]]) {
	st := &step{callable: true, terminal: true, publishes: true, inFlight: defaultInFlight}
	var partition func(T) string
	st.add = func(key string, m *meter, opt ...glow.NodeOpt) error {
		opt = append(opt, glow.Key(key), glow.StreamFunc(func(ctx context.Context, in <-chan any, _ func(any)) error {
			p := &publisher[T]{step: st, meter: m, queue: queue, codec: codec, partition: partition}
			return p.run(ctx, in)
		}))
		_, err := s.p.net.AddNode(opt...)
		return err
	}
	s.p.append("through", st, opt, s.step)
	if queue == nil {
		s.p.reject(st, fmt.Errorf("%w: a queue is needed", ErrBadOption))
	}
	if codec == nil {
		s.p.reject(st, errNoCodec)
	}
	var err error
	if partition, err = partitioner[T](st, queue); err != nil {
		s.p.reject(st, err)
	}

	receive := []StepOpt{Key(st.key + "-receive"), MaxInFlight(st.inFlight)}
	if st.ackTimeoutSet {
		receive = append(receive, AckTimeout(st.ackTimeout))
	}
	if st.partSet {
		receive = append(receive, Part(st.partName))
	}
	received := consume[Message](s.p, queue, receive)
	received.step.behind = st
	return decode(received, codec, []StepOpt{Key(st.key + "-decode"), Replicas(max(1, st.replicas))})
}

const (
	// maxPublish is how many messages Through publishes with one call.
	maxPublish = 1000
	// Through waits this long before it tries again to publish to a queue that is full.
	fullWaitFirst, fullWaitMost = 5 * time.Millisecond, time.Second
)

// publisher sends the items of one node to a queue. Items that arrive while it publishes go into the next call, so there are
// few calls when they are slow, and no delay when they are fast.
type publisher[T any] struct {
	step  *step
	meter *meter
	queue Queue
	codec Codec[T]

	partition func(T) string // nil if messages have no key
}

// letter is an item to publish.
type letter struct {
	message Message
	origin  *origin // nil if the item doesn't come from Consume
}

func (p *publisher[T]) run(ctx context.Context, in <-chan any) error {
	publishCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var waiting []letter
	var publishing chan error // nil if nothing is being published
	for {
		if publishing == nil && len(waiting) > 0 && ctx.Err() == nil {
			group := waiting
			waiting = nil
			publishing = make(chan error, 1)
			p.meter.set(busy)
			go func() { publishing <- p.publish(publishCtx, group) }()
		}
		if publishing == nil && in == nil {
			return nil
		}
		input := in
		if len(waiting) == maxPublish {
			input = nil
		}
		select {
		case err := <-publishing:
			p.meter.set(idle)
			if err != nil {
				return err
			}
			publishing = nil
			if ctx.Err() != nil {
				return nil
			}
		case d, ok := <-input:
			if !ok {
				in = nil
				continue
			}
			p.meter.count()
			if _, from := open(d); from != nil && from.gone() {
				from.lose()
				continue
			}
			l, err := p.pack(ctx, d)
			if err != nil {
				if l.origin != nil && ctx.Err() == nil {
					l.origin.fail()
				}
				p.meter.gaveUp()
				if publishing != nil {
					cancel()
					<-publishing
				}
				return err
			}
			waiting = append(waiting, l)
		}
	}
}

func (p *publisher[T]) pack(ctx context.Context, data any) (letter, error) {
	data, from := open(data)
	l := letter{origin: from}
	// The type is right, unless it is nil of an interface type, and that is the zero value
	item, _ := data.(T)
	if from != nil {
		ctx = &tracked{Context: ctx, in: from}
	}
	m, err := NewMessage(ctx, p.codec, item)
	if err != nil {
		return l, err
	}
	if p.step.headers != nil {
		for name, value := range p.step.headers(ctx) {
			if strings.HasPrefix(name, reservedHeader) {
				return l, fmt.Errorf("%w: the name %s of Headers is reserved", ErrBadOption, name)
			}
			m.Headers[name] = value
		}
	}
	l.message = m
	if p.partition != nil {
		l.message.Key = p.partition(item)
	}
	if l.message.ID == "" {
		// Set it here and not in the queue, so that it stays the same if the message is published again
		l.message.ID = rand.Text()
	}
	return l, nil
}

// publish sends the letters, and tells that their items are done.
func (p *publisher[T]) publish(ctx context.Context, group []letter) error {
	wait := Exponential(fullWaitFirst, fullWaitMost)
	size := len(group)
	full := 0 // number of times in a row that there was no room
	for len(group) > 0 {
		n := min(size, len(group))
		s := &posting{part: group[:n]}
		rest := group[n:]
		callCtx := tracking(ctx, s.part)
		attempts, done, err := p.step.attempt(callCtx, p.meter, func() error {
			return p.send(ctx, callCtx, s)
		})
		part := s.part
		group = slices.Concat(part, rest)
		if s.progress {
			full = 0
		}
		switch {
		case !done:
			return nil
		case errors.Is(err, ErrQueueFull):
			if len(part) > 1 && !s.told {
				// There may be room for some of them
				size = len(part) / 2
				continue
			}
			full++
			if p.waitForRoom(ctx, wait(full), part[0]) {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			part[0].origin.flags.Or(cutShort)
			part[0].origin.done()
			group = group[1:]
			continue
		case isPermanent(err) && len(part) > 1 && !s.told:
			// Find the message that is to blame, and publish the others
			size = len(part) / 2
			continue
		case err != nil:
			if ctx.Err() == nil && isPermanent(err) {
				if s.told {
					part = s.refused
				}
				for _, l := range part {
					if l.origin != nil {
						l.origin.fail()
					}
				}
			}
			if !isFatal(err) {
				p.meter.gaveUp()
			}
			return afterAttempts(attempts, err)
		}
		full = 0
		size *= 2
	}
	return nil
}

// posting is what is left of a group while it is published.
type posting struct {
	part     []letter // not stored yet
	told     bool     // set if the last call has told which messages are not stored
	refused  []letter // the ones that can never be stored, if told
	progress bool     // set if some of them are stored
}

// send calls Publish once. The letters that are stored are done, the others stay in the part.
func (p *publisher[T]) send(ctx, callCtx context.Context, s *posting) error {
	s.told, s.refused = false, nil
	if s.part = stillOurs(s.part); len(s.part) == 0 {
		return nil
	}
	messages := make([]Message, len(s.part))
	for i, l := range s.part {
		messages[i] = l.message
	}
	err := p.queue.Publish(ctx, messages...)
	if err == nil {
		stored(s.part)
		s.part, s.progress = nil, true
		return nil
	}

	if e, ok := errors.AsType[*PublishError](err); ok && len(e.Errs) == len(s.part) {
		s.told = true
		var left []letter
		var refused, failed error // the first of each kind
		for i, l := range s.part {
			err := e.Errs[i]
			if err == nil {
				stored(s.part[i : i+1])
				s.progress = true
				continue
			}
			left = append(left, l)
			switch {
			case errors.Is(err, ErrQueueFull):
			case isPermanent(err):
				s.refused = append(s.refused, l)
				refused = cmp.Or(refused, err)
			default:
				failed = cmp.Or(failed, err)
			}
		}
		s.part = left
		switch {
		case len(left) == 0:
			return nil
		case refused != nil:
			err = refused
		case failed != nil:
			err = failed
		default:
			err = ErrQueueFull
		}
		if c := trackedOf(callCtx); c != nil {
			c.in = left[0].origin // the one before may be done
		}
	}
	if errors.Is(err, ErrQueueFull) {
		return Permanent(err) // waiting for room is not a retry
	}
	return err
}

// stored tells that the messages are safe.
func stored(all []letter) {
	for _, l := range all {
		if l.origin != nil {
			l.origin.flags.Or(finished)
			l.origin.done()
		}
	}
}

// stillOurs leaves out the letters whose items were taken back by their source.
func stillOurs(all []letter) []letter {
	if !slices.ContainsFunc(all, func(l letter) bool { return l.origin != nil && l.origin.gone() }) {
		return all
	}
	var left []letter
	for _, l := range all {
		if l.origin != nil && l.origin.gone() {
			l.origin.lose()
			continue
		}
		left = append(left, l)
	}
	return left
}

// tracking returns a context that tells the items of the letters, if all of them come from Consume. If the call is given up, they
// go back to their source.
func tracking(ctx context.Context, part []letter) context.Context {
	for _, l := range part {
		if l.origin == nil {
			return ctx
		}
	}
	return &tracked{Context: ctx, in: part[0].origin}
}

// waitForRoom returns false if there is no point in waiting any longer.
//
// When the run is stopped, nothing takes messages out of the queue anymore, so waiting would only use up the grace period.
// An item of Consume can go back to its source instead. Other items would be lost, so there is still hope for them.
func (p *publisher[T]) waitForRoom(ctx context.Context, d time.Duration, l letter) bool {
	var stopped chan struct{}
	if l.origin != nil {
		stopped = p.meter.runNow().stopped
	}
	p.meter.set(waiting)
	defer p.meter.set(busy)
	return sleep(ctx, stopped, d)
}

// sameQueue reports whether a and b are the same queue.
func sameQueue(a, b Queue) bool {
	return reflect.ValueOf(a).Comparable() && reflect.ValueOf(b).Comparable() && a == b
}
