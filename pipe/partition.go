package pipe

import (
	"errors"
	"fmt"
)

// ErrBadPartition is returned when [PartitionBy] is used with a step other than [Through], with a function for items of another
// type, or with a queue that doesn't keep keys together, see [KeyedQueue].
var ErrBadPartition = errors.New("bad partition")

// KeyedQueue is a [Queue] that can keep messages with the same [Message.Key] together. [PartitionBy] needs one.
//
// While a message with a key is in progress in one process, no other process gets a message with that key. A message is in
// progress until its Ack or Release is called, or until the queue takes it back, for example because the process has crashed.
// After that, the key may move to another process. Messages without a key can go anywhere.
//
// Package [github.com/lnashier/glow/pipe/queuetest] has tests for it.
type KeyedQueue interface {
	Queue
	// KeepsKeys reports whether the queue does that the way it is configured. It is called when the pipeline is built, so it
	// should not need a connection.
	KeepsKeys() bool
}

// PartitionBy keeps items with the same key in one process at a time, when several of them receive from the queue of a [Through].
// Use it before a [BatchBy] to get full batches, or when two processes must not work on the same customer at the same time:
//
//	saved, unreadable := pipe.Through(orders, queue, codec, pipe.PartitionBy(customerOf))
//	pipe.BatchBy(saved, customerOf, 100, time.Second).Capture(store)
//
// It sets [Message.Key], and the queue does the rest, so the queue must be a [KeyedQueue]. Items with an empty key can go to
// any process.
//
// There is no promise about the order: an item that is delivered again comes after later ones. Inside of a process, [Replicas]
// can work on items with the same key at the same time. And a process that was cut off from the queue for longer than its timeout
// may still be working when the key has moved on, so go on to make changes safe to repeat, see [DeliveryOf].
//
// The function must take the type of the items that Through gets.
func PartitionBy[T any](key func(item T) string) StepOpt {
	return func(s *step) {
		s.partitioned = true
		s.partition = nil
		if key != nil {
			s.partition = key
		}
	}
}

// partitioner returns the function given to PartitionBy, or nil if there is none.
func partitioner[T any](s *step, queue Queue) (func(T) string, error) {
	if !s.partitioned {
		return nil, nil
	}
	if s.partition == nil {
		return nil, fmt.Errorf("%w: a function is needed", ErrBadPartition)
	}
	key, ok := s.partition.(func(T) string)
	if !ok {
		return nil, fmt.Errorf("%w: got a %T, want a %T", ErrBadPartition, s.partition, key)
	}
	if queue == nil {
		return key, nil // that is reported already
	}
	if k, ok := queue.(KeyedQueue); !ok || !k.KeepsKeys() {
		return nil, fmt.Errorf("%w: the queue doesn't keep messages with the same key together", ErrBadPartition)
	}
	return key, nil
}
