package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

// Recording is what customers upload.
type Recording struct {
	Customer string
	Seconds  int
}

// Transcript is the text of a recording.
type Transcript struct {
	Customer string
	Text     string
}

// transcribe is the first program. It reads recordings from one queue, and publishes transcripts to another one.
// Any number of copies can run at the same time.
func transcribe(ctx context.Context, serve, first int, uploads, texts pipe.Queue) error {
	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(5*time.Second))

	// Work that is slow needs few items in progress, so that other copies can take the rest
	received := pipe.Consume(p, uploads, pipe.Key("receive"), pipe.MaxInFlight(8))
	recordings, unreadable := pipe.Decode(received, pipe.JSON[Recording](), pipe.Key("decode"))
	unreadable.Capture(reject, pipe.Key("reject"))

	transcripts := recordings.Map(speechToText, pipe.Key("transcribe"), pipe.Replicas(4))

	// A recording is acknowledged once its transcript is in the next queue
	messages := transcripts.Map(toMessage, pipe.Key("encode"))
	pipe.Batch(messages, 100, 20*time.Millisecond, pipe.Key("batch")).Capture(func(ctx context.Context, batch []pipe.Message) error {
		return texts.Publish(ctx, batch...)
	}, pipe.Key("publish"), pipe.Retry(5, pipe.Exponential(10*time.Millisecond, time.Second)))

	if serve > 0 {
		show(serve, first, "transcribe", p)
	}
	return p.Run(ctx)
}

// Both programs use the same version. To change what a transcript looks like, first deploy programs that read "1" and "2", then
// ones that write "2".
var transcriptCodec = pipe.Versions(pipe.JSON[Transcript](), "1")

// toMessage makes a message with the ID of the item. If a recording is transcribed twice, both messages have the same ID.
func toMessage(ctx context.Context, t Transcript, emit pipe.Emit[pipe.Message]) error {
	m, err := pipe.NewMessage(ctx, transcriptCodec, t)
	if err != nil {
		return err
	}
	m.Key = t.Customer
	emit(m)
	return nil
}

// store is the second program. It reads transcripts, and stores them.
func store(ctx context.Context, serve, first int, texts pipe.Queue) error {
	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(5*time.Second))

	transcripts, unreadable := pipe.Decode(pipe.Consume(p, texts, pipe.Key("receive")), transcriptCodec, pipe.Key("decode"))
	unreadable.Capture(reject, pipe.Key("reject"))

	unstored := pipe.TryCapture(transcripts, func(ctx context.Context, t Transcript) error {
		if rand.IntN(20) == 0 {
			return fmt.Errorf("database is busy")
		}
		// A real program uses the ID as the key of an insert, so that a second one has no effect
		id, _ := pipe.DeliveryOf(ctx)
		fmt.Println("stored", id)
		return nil
	}, pipe.Key("store"), pipe.Replicas(4))
	unstored.Redeliver(pipe.Exponential(10*time.Millisecond, time.Second), pipe.Uncounted(), pipe.Key("unstored"))

	if serve > 0 {
		show(serve, first, "store", p)
	}
	return p.Run(ctx)
}

// speechToText stands for work that takes long.
func speechToText(ctx context.Context, r Recording, emit pipe.Emit[Transcript]) error {
	select {
	case <-time.After(time.Duration(r.Seconds) * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	emit(Transcript{r.Customer, fmt.Sprintf("%d seconds of speech", r.Seconds)})
	return nil
}

func reject(_ context.Context, f pipe.Failed[pipe.Message]) error {
	fmt.Println("rejected", f.Item.ID, f.Err)
	return nil
}
