package main

import (
	"context"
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
	leaseFor = 2 * time.Second // the service delivers a message again if nobody extends the lease
)

// Publish returns nil only when the service has confirmed all the messages.
func (a *Adapter) Publish(ctx context.Context, messages ...pipe.Message) error {
	for batch := range slices.Chunk(messages, maxBatch) {
		if err := a.service.Send(ctx, batch); err != nil {
			return fmt.Errorf("send: %w", err)
		}
	}
	return nil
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
	stop    context.CancelFunc
	stopped sync.WaitGroup
}

func (a *Adapter) hold(l Lease) *held {
	ctx, cancel := context.WithCancel(context.Background()) // not the context of Receive
	h := &held{service: a.service, lease: l, stop: cancel}
	h.stopped.Go(func() {
		ticker := time.NewTicker(leaseFor / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// If it fails, there is time for a few more tries
				_ = h.service.Extend(ctx, l.Receipt, leaseFor)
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
