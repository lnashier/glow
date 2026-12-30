package main

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Kafka knows only one number for each partition: the position. Everything before it is done. But messages are done in any order, and
// some come back. So this file keeps track of each message, and puts what Kafka doesn't know into a note that is stored with the
// position. After a crash, the next process goes on from there.

const (
	// Kafka stores up to 4096 bytes with a position, unless it is configured otherwise.
	maxNote = 4000
	// A partition is paused with so many open messages. Up to two more calls can be on their way, and all of them fit into the note.
	mostOpen = 900
	// A partition is also paused if one message holds back the position for so many others.
	mostAhead = 5000
)

// partition is what this process knows about one partition. It is not safe for concurrent use.
type partition struct {
	id      int32
	next    int64             // offset after the last message that was ever received, -1 if nothing is known yet
	open    map[int64]*record // received, and not done
	known   map[int64]int     // number of deliveries of messages that the note calls open, until they are received again
	out     int               // open messages in the pipeline
	changed bool              // set if there is something to store
}

// record is a message that is not done.
type record struct {
	*kgo.Record
	part       *partition
	place      place
	deliveries int // includes the current one
	due        time.Time
}

// place tells where a record is. It is always in one of them.
type place int

const (
	resting place = iota // it was given back, and waits until it is due
	counted              // it is about to go into the pipeline, and this delivery is counted already
	handed               // it is in the pipeline
)

func newPartition(id int32) *partition {
	return &partition{id: id, next: -1, open: make(map[int64]*record), known: make(map[int64]int)}
}

// restore begins with what was stored for the partition. If there is no position yet, there is nothing to restore.
func (p *partition) restore(position int64, note string) {
	if position < 0 {
		return
	}
	p.next = position
	if next, known, err := readNote(position, note); err == nil {
		// The first position that is stored must include all of this, also what was not received again by then
		p.next, p.known = next, known
	}
}

// receive counts a delivery of the message. It returns nil if the message was done before.
func (p *partition) receive(r *kgo.Record) *record {
	if p.open[r.Offset] != nil {
		return nil // the client doesn't do that
	}
	deliveries, ok := p.known[r.Offset]
	if r.Offset < p.next && !ok {
		return nil
	}
	delete(p.known, r.Offset)
	p.next = max(p.next, r.Offset+1)
	rec := &record{Record: r, part: p, place: counted, deliveries: deliveries + 1}
	p.open[r.Offset] = rec
	p.changed = true
	return rec
}

// wake counts a delivery of each message that is due again, and returns them, and how long to wait for the next one.
func (p *partition) wake(now time.Time) (due []*record, wait time.Duration) {
	wait = time.Hour
	for _, rec := range p.open {
		if rec.place != resting {
			continue
		}
		if d := rec.due.Sub(now); d > 0 {
			wait = min(wait, d)
			continue
		}
		rec.place = counted
		rec.deliveries++
		p.changed = true
		due = append(due, rec)
	}
	slices.SortFunc(due, func(a, b *record) int { return int(a.Offset - b.Offset) })
	return due, wait
}

// handOut is called when the message goes into the pipeline.
func (p *partition) handOut(rec *record) {
	rec.place = handed
	p.out++
}

// done is called when the message has left the pipeline for good.
func (p *partition) done(rec *record) {
	delete(p.open, rec.Offset)
	p.out--
	p.changed = true
}

// giveBack is called when the message has left the pipeline, and is to be delivered again.
func (p *partition) giveBack(rec *record, due time.Time, uncounted bool) {
	rec.place, rec.due = resting, due
	if uncounted {
		rec.deliveries--
	}
	p.out--
	p.changed = true
}

// withdraw takes back what is counted, but not in the pipeline yet.
func (p *partition) withdraw() {
	for _, rec := range p.open {
		if rec.place == counted {
			rec.place, rec.due = resting, time.Time{}
			rec.deliveries--
			p.changed = true
		}
	}
}

// position returns the offset of the first message that is not done.
func (p *partition) position() int64 {
	first := p.next
	for offset := range p.open {
		first = min(first, offset)
	}
	for offset := range p.known {
		first = min(first, offset)
	}
	return first
}

// full reports whether the partition should be paused. That must end by itself, so it can only be for messages that are here. The ones
// that the note calls open still have to be received again.
func (p *partition) full() bool {
	return len(p.open) >= mostOpen || len(p.known) == 0 && p.next-p.position() > mostAhead
}

// snapshot returns what to store.
func (p *partition) snapshot() (position int64, note string) {
	open := maps.Clone(p.known)
	for offset, rec := range p.open {
		open[offset] = rec.deliveries
	}
	position = p.position()
	return position, writeNote(position, p.next, open)
}

const noteMark = "glow1:" // other programs may store something else

// writeNote describes the messages from the position to next. Those in open are not done, and all the others are. If that doesn't
// fit, the note ends earlier, and the messages after that count as never received.
func writeNote(position, next int64, open map[int64]int) string {
	offsets := slices.Sorted(maps.Keys(open))
	for {
		b := binary.AppendUvarint(nil, uint64(next-position))
		last := position
		for _, offset := range offsets {
			b = binary.AppendUvarint(b, uint64(offset-last))
			b = binary.AppendUvarint(b, uint64(max(0, open[offset])))
			last = offset
		}
		if note := noteMark + base64.RawStdEncoding.EncodeToString(b); len(note) <= maxNote {
			return note
		}
		next = offsets[len(offsets)*3/4]
		offsets = offsets[:len(offsets)*3/4]
	}
}

var errNote = errors.New("this is not a note, or it is damaged")

func readNote(position int64, note string) (next int64, open map[int64]int, err error) {
	text, ok := strings.CutPrefix(note, noteMark)
	if !ok {
		return 0, nil, errNote
	}
	b, err := base64.RawStdEncoding.DecodeString(text)
	if err != nil {
		return 0, nil, errNote
	}
	read := func() (n int64) {
		v, size := binary.Uvarint(b)
		if size <= 0 || v > 1<<62 {
			ok = false
			return 0
		}
		b = b[size:]
		return int64(v)
	}
	next = position + read()
	open = make(map[int64]int)
	for offset := position; ok && len(b) > 0; {
		offset += read()
		deliveries := read()
		if _, twice := open[offset]; twice || offset >= next {
			ok = false
		}
		open[offset] = int(deliveries)
	}
	if !ok {
		return 0, nil, errNote
	}
	return next, open, nil
}
