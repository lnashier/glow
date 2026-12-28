package pipe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	// ErrBadHeaders is returned when [Headers] is used with a step other than [Through], or sets a name that starts with
	// glow-, as these are reserved.
	ErrBadHeaders = errors.New("bad headers")
	// ErrVersion is the error of messages that [Decode] and [Through] can't decode because their version is not in [Versions].
	ErrVersion = errors.New("unknown version")
	// ErrBadVersions is returned when [Versions] has an empty one.
	ErrBadVersions = errors.New("bad versions")
)

const (
	reservedHeader = "glow-"
	versionHeader  = reservedHeader + "version"
)

// HeadersOf returns the headers of the message that an item comes from. Call it with the context of a function that processes
// a single item, or with the context that middleware gets. The map is a copy, and never nil.
//
// It works like [DeliveryOf]: there are none for a [Batch] and everything made from it, and for items that don't come from a
// [Queue] or another [Source] of messages.
func HeadersOf(ctx context.Context) map[string]string {
	c := trackedOf(ctx)
	headers := make(map[string]string)
	if c == nil || c.in == nil || c.in.root == nil {
		return headers
	}
	for name, value := range c.in.root.headers {
		if !strings.HasPrefix(name, reservedHeader) {
			headers[name] = value
		}
	}
	return headers
}

// Headers sets headers of the messages that [Through] publishes, for example to follow an item through several queues.
// f is called for each item, with a context for [DeliveryOf] and [HeadersOf].
//
// Through also passes on the headers of the message that an item comes from. If f returns the same name, that one counts.
func Headers(f func(ctx context.Context) map[string]string) StepOpt {
	return func(s *step) {
		s.headersSet = true
		s.headers = f
	}
}

// NewMessage returns a message with the item, to publish it from a function of a step. Call it with the context of the function.
//
// The message has the ID of the item that the function is processing, see [DeliveryOf], so publishing it again makes a copy and
// not another item. Make only one message for each item, or set the ID.
// Set it too if the item comes from a [Batch], as there is none then. The message also gets the headers of the one that the
// item comes from, and the version if the codec has [Versions]. To publish many messages with one call, make them in a
// [Stream.Map] before a [Batch].
func NewMessage[T any](ctx context.Context, codec Codec[T], item T) (Message, error) {
	body, err := codec.Encode(item)
	if err != nil {
		return Message{}, fmt.Errorf("encode item: %w", err)
	}
	m := Message{Body: body, Headers: HeadersOf(ctx)}
	m.ID, _ = DeliveryOf(ctx)
	if v, ok := codec.(versions); ok {
		m.Headers[versionHeader] = v.written()
	}
	return m, nil
}

// Versions adds a version to the messages of a codec. It writes the version write, and reads that one and those in alsoRead.
// Use it when programs of different versions share a queue, for example during a deploy.
//
// [Through] and [NewMessage] put the version into a header of the message. [Decode] fails with [ErrVersion] if a message has
// another version, before it calls the codec. Such a message may only be too new for this process, so don't throw it away:
//
//	orders, unreadable := pipe.Decode(messages, pipe.Versions(pipe.JSON[Order](), "2", "1"))
//
// Messages without a version are decoded. A codec without Versions ignores the version.
func Versions[T any](codec Codec[T], write string, alsoRead ...string) Codec[T] {
	if codec == nil {
		return nil
	}
	return versionedCodec[T]{codec, write, alsoRead}
}

// versions is implemented by the codec of [Versions].
type versions interface {
	written() string
	check(Message) error
	valid() bool
}

type versionedCodec[T any] struct {
	Codec[T]
	write    string
	alsoRead []string
}

func (c versionedCodec[T]) written() string {
	return c.write
}

func (c versionedCodec[T]) valid() bool {
	return c.write != "" && !slices.Contains(c.alsoRead, "")
}

func (c versionedCodec[T]) check(m Message) error {
	v, ok := m.Headers[versionHeader]
	if !ok || v == c.write || slices.Contains(c.alsoRead, v) {
		return nil
	}
	return fmt.Errorf("%w: %q", ErrVersion, v)
}

// checkVersions returns an error if the codec has versions that can't be used.
func checkVersions(codec any) error {
	if v, ok := codec.(versions); ok && !v.valid() {
		return fmt.Errorf("%w: a version must not be empty", ErrBadVersions)
	}
	return nil
}
