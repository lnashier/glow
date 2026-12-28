package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// Queues has the queues of the pipeline. Processes that run different parts must share them.
type Queues struct {
	Photos, Previews pipe.Queue
}

// newPipeline builds the whole pipeline. Every process does that, and then runs all of it or some parts:
//
//   - resize makes a preview of each photo. It needs a lot of processor time.
//   - store saves the previews. It has a limit, which all processes share.
func newPipeline(q Queues, limiter pipe.Limiter) *pipe.Pipeline {
	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(5*time.Second))

	uploads := pipe.Consume(p, q.Photos, pipe.Key("photos"), pipe.Part("resize"), pipe.MaxInFlight(8))
	photos, unreadable := pipe.Decode(uploads, pipe.JSON[Photo](), pipe.Key("photos-decode"))
	unreadable.Capture(reject, pipe.Key("reject-photo"))
	made := photos.Map(resize, pipe.Key("resize"), pipe.Replicas(4))

	// Here the pipeline is cut in two
	previews, unreadable := pipe.Through(made, q.Previews, pipe.JSON[Preview](), pipe.Key("previews"), pipe.Part("store"))
	unreadable.Capture(reject, pipe.Key("reject-preview"))

	unstored := pipe.TryCapture(previews, store, pipe.Key("store"), pipe.Replicas(4), pipe.RateLimiter(limiter))
	unstored.Redeliver(pipe.Exponential(10*time.Millisecond, time.Second), pipe.Uncounted(), pipe.Key("unstored"))
	return p
}

// Photo is a picture that somebody has uploaded.
type Photo struct {
	Name   string
	Pixels int
}

// Preview is a small version of a photo.
type Preview struct {
	Name   string
	Pixels int
}

func resize(ctx context.Context, photo Photo, emit pipe.Emit[Preview]) error {
	select {
	case <-time.After(20 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	emit(Preview{photo.Name, photo.Pixels / 10})
	return nil
}

func store(ctx context.Context, preview Preview) error {
	if rand.IntN(20) == 0 {
		return fmt.Errorf("storage is busy")
	}
	// A real program uses the ID as the name of the file, so that storing it again has no effect
	id, _ := pipe.DeliveryOf(ctx)
	fmt.Println("stored", id, preview.Pixels)
	return nil
}

func reject(_ context.Context, f pipe.Failed[pipe.Message]) error {
	fmt.Println("rejected", f.Item.ID, f.Err)
	return nil
}
