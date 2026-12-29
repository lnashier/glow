package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
)

// Adapter makes a hosted queue usable by a pipeline. It is all that Glow needs to know about the service.
type Adapter struct {
	service *Service
}

var _ pipe.Queue = (*Adapter)(nil) // the compiler tells what is missing

const (
	maxBatch = 10              // the service accepts and returns up to 10 messages at once
	maxSize  = 1 << 20         // the service refuses a message with a larger body
	leaseFor = 2 * time.Second // the service delivers a message again if nobody extends the lease
)

// Publish returns nil only when the service has confirmed all the messages. Otherwise, the error tells which ones are not stored.
func (a *Adapter) Publish(ctx context.Context, messages ...pipe.Message) error {
	var errs []error // one for each message
	for batch := range slices.Chunk(messages, maxBatch) {
		results, err := a.service.Send(ctx, batch)
		if err != nil {
			results = slices.Repeat([]error{fmt.Errorf("send: %w", err)}, len(batch)) // the whole call has failed
		}
		for _, err := range results {
			if errors.Is(err, errTooLarge) {
				err = pipe.Permanent(err) // trying again can't help
			}
			errs = append(errs, err)
		}
	}
	return pipe.NewPublishError(errs) // nil if all the errors are nil
}

// Receive asks the service for messages until ctx is done.
func (a *Adapter) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	for {
		// It waits for a while if there are no messages
		leases, err := a.service.Lease(ctx, maxBatch, leaseFor)
		if ctx.Err() != nil {
			return nil // told to stop, which is not an error
		}
		if err != nil {
			return fmt.Errorf("lease: %w", err)
		}

		// emit can wait for a long time, so keep all of them from the start
		held := make([]*held, len(leases))
		for i, l := range leases {
			held[i] = a.hold(l)
		}
		for i, h := range held {
			if !emit(pipe.Delivery[pipe.Message]{
				Item:    h.lease.Message,
				ID:      h.lease.Message.ID,
				Attempt: h.lease.Deliveries,
				Ack:     h.ack,
				Release: h.release,
				Context: h.taken,
			}) {
				// This message and the ones after it still belong to the service
				for _, h := range held[i:] {
					_ = h.release(context.WithoutCancel(ctx), pipe.Redelivery{})
				}
				return nil
			}
		}
	}
}

// held is a message in progress. Its lease is extended until Ack or Release is called, and that can be long after Receive has
// returned. If the process crashes, nobody extends the lease, and the service delivers the message again.
type held struct {
	service *Service
	lease   Lease
	taken   context.Context // done when the message doesn't belong to us anymore
	stop    context.CancelFunc
	stopped sync.WaitGroup
}

func (a *Adapter) hold(l Lease) *held {
	ctx, cancel := context.WithCancel(context.Background()) // not the context of Receive
	taken, lost := context.WithCancel(context.Background())
	h := &held{service: a.service, lease: l, taken: taken, stop: cancel}
	h.stopped.Go(func() {
		defer lost()                      // when we let go of the message, it makes no difference anymore
		until := time.Now().Add(leaseFor) // the end of the lease
		ticker := time.NewTicker(leaseFor / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				begin := time.Now()
				err := h.service.Extend(ctx, l.Receipt, leaseFor)
				switch {
				case err == nil:
					until = begin.Add(leaseFor)
				case errors.Is(err, errReceipt) || time.Now().After(until):
					return // somebody else has the message, or can get it
				}
				// Otherwise, there is time for a few more tries
			}
		}
	})
	return h
}

func (h *held) ack(ctx context.Context) error {
	defer h.letGo() // not earlier, as Delete can take longer than the lease
	return h.service.Delete(ctx, h.lease.Receipt)
}

func (h *held) release(ctx context.Context, r pipe.Redelivery) error {
	h.letGo()
	// This service counts every delivery, so there is nothing to do for r.Uncounted
	return h.service.Extend(ctx, h.lease.Receipt, r.After)
}

// letGo waits for the last call of Extend, which could undo the one of release otherwise.
func (h *held) letGo() {
	h.stop()
	h.stopped.Wait()
}
