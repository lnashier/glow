package main

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Processes work on a partition one after the other. Each of them stops at any time, with or without a word, and the next one knows
// only what was stored. Everything has to be compared with what really happened.
func TestPartition(t *testing.T) {
	t.Parallel()
	for seed := range 300 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rnd := rand.New(rand.NewPCG(uint64(seed), 0))
			const messages = 400
			var log []int64 // offsets in the partition, with gaps
			for offset := rnd.Int64N(5); len(log) < messages; offset += 1 + rnd.Int64N(3)*rnd.Int64N(2) {
				log = append(log, offset)
			}
			done := map[int64]bool{}                            // that was stored
			started, stored := map[int64]int{}, map[int64]int{} // number of deliveries, and what is known after a crash
			position, note := int64(-1), ""
			now := time.Now()

			for life := 0; len(done) < messages; life++ {
				if life > 200 {
					t.Fatalf("only %d of %d messages are done", len(done), messages)
				}
				p := newPartition(0)
				p.restore(position, note)
				started = maps.Clone(stored)
				unstored := map[int64]bool{} // done, but the next process may not know that
				store := func() {
					position, note = p.snapshot()
					for offset := range unstored {
						done[offset] = true
					}
					clear(unstored)
					stored = maps.Clone(started)
				}
				at := 0
				for at < len(log) && log[at] < position {
					if !done[log[at]] {
						t.Fatalf("%d is before the position %d, but not done", log[at], position)
					}
					at++
				}
				if life > 0 && rnd.IntN(2) == 0 {
					store() // right away, before anything was received
				}
				var ready, out []*record
				take := func(rec *record) {
					started[rec.Offset]++
					if rec.deliveries != started[rec.Offset] {
						t.Fatalf("%d is delivered for the %dth time, but it says %d", rec.Offset, started[rec.Offset], rec.deliveries)
					}
					ready = append(ready, rec)
				}
				for range 1 + rnd.IntN(200) {
					switch rnd.IntN(6) {
					case 0, 1:
						for range rnd.IntN(30) {
							if at == len(log) || p.full() {
								break
							}
							offset := log[at]
							at++
							rec := p.receive(&kgo.Record{Offset: offset})
							if rec == nil != done[offset] {
								t.Fatalf("%d: received is %t, but done is %t", offset, rec != nil, done[offset])
							}
							if rec != nil {
								take(rec)
							}
						}
						store() // before they go into the pipeline
					case 2:
						for len(ready) > 0 && rnd.IntN(10) > 0 {
							p.handOut(ready[0])
							out, ready = append(out, ready[0]), ready[1:]
						}
					case 3:
						for len(out) > 0 && rnd.IntN(10) > 0 {
							i := rnd.IntN(len(out))
							rec := out[i]
							out = append(out[:i], out[i+1:]...)
							if rnd.IntN(4) > 0 {
								p.done(rec)
								unstored[rec.Offset] = true
								continue
							}
							uncounted := rnd.IntN(2) == 0
							p.giveBack(rec, now.Add(time.Duration(rnd.IntN(3))*time.Second), uncounted)
							if uncounted {
								started[rec.Offset]--
							}
						}
					case 4:
						now = now.Add(time.Second)
						due, _ := p.wake(now)
						for _, rec := range due {
							take(rec)
						}
						store()
					case 5:
						store()
					}
					if p.out != len(out) {
						t.Fatalf("%d messages are in the pipeline, not %d", len(out), p.out)
					}
				}
				if rnd.IntN(2) == 0 { // it stops gracefully
					for _, rec := range out {
						p.giveBack(rec, now, true)
						started[rec.Offset]--
					}
					for _, rec := range ready {
						started[rec.Offset]--
					}
					p.withdraw()
					store()
				}
			}
		})
	}
}

// More messages are open than a note can describe. The first ones are still in it, and nothing is lost.
func TestLongNote(t *testing.T) {
	p := newPartition(0)
	p.restore(1_000_000, "")
	for i := range int64(9000) {
		rec := p.receive(&kgo.Record{Offset: 1_000_000 + i*200})
		p.handOut(rec)
		if i%2 == 1 {
			p.done(rec)
		}
	}
	position, note := p.snapshot()
	if position != 1_000_000 || len(note) > maxNote || len(note) < maxNote/2 {
		t.Fatalf("position %d, and a note of %d bytes", position, len(note))
	}
	q := newPartition(0)
	q.restore(position, note)
	remembered := 0
	for i := range int64(9000) {
		offset := 1_000_000 + i*200
		again := q.receive(&kgo.Record{Offset: offset}) != nil
		if i%2 == 0 && !again {
			t.Fatalf("%d is lost", offset)
		}
		if i%2 == 1 && !again {
			remembered++
		}
	}
	if remembered < 300 {
		t.Errorf("only %d messages are known to be done", remembered)
	}
}

// As many messages as a partition may have open fit into a note, also if they are far apart and come again and again.
func TestNoteOfFullPartition(t *testing.T) {
	open := map[int64]int{}
	for i := range int64(mostOpen + 2*mostRecords) {
		open[i*3] = 100
	}
	next := int64(mostOpen+2*mostRecords) * 3
	got, known, err := readNote(0, writeNote(0, next, open))
	if err != nil || got != next || len(known) != len(open) {
		t.Errorf("got %d of %d messages until %d, err %v", len(known), len(open), got, err)
	}
}

// The process has stopped when a message was holding back the position for many others. The next one must not pause the partition before
// it has the message.
func TestFullAgain(t *testing.T) {
	p := newPartition(0)
	p.restore(0, "")
	stuck := p.receive(&kgo.Record{Offset: 0})
	p.handOut(stuck)
	for offset := int64(1); !p.full(); offset++ {
		rec := p.receive(&kgo.Record{Offset: offset})
		p.handOut(rec)
		p.done(rec)
	}
	if p.next != mostAhead+1 {
		t.Errorf("it is full after %d messages", p.next)
	}
	q := newPartition(0)
	q.restore(p.snapshot())
	if q.full() {
		t.Error("it is paused before the message can come again")
	}
	if rec := q.receive(&kgo.Record{Offset: 0}); rec == nil || rec.deliveries != 2 || !q.full() {
		t.Errorf("got %+v, and full is %t", rec, q.full())
	}

	// The same with many open messages
	many := map[int64]int{}
	for offset := range int64(mostOpen + 100) {
		many[offset] = 1
	}
	q = newPartition(0)
	q.restore(0, writeNote(0, mostOpen+100, many))
	for offset := int64(0); !q.full(); offset++ {
		if q.receive(&kgo.Record{Offset: offset}) == nil {
			t.Fatalf("%d is lost", offset)
		}
	}
	if len(q.open) != mostOpen {
		t.Errorf("it is full with %d messages", len(q.open))
	}
}

func TestBadNote(t *testing.T) {
	good := writeNote(5, 90, map[int64]int{7: 1, 50: 3})
	for _, note := range []string{"", "x", noteMark, noteMark + "!", "written by another program", good[:len(good)-1], strings.Replace(good, "1", "2", 1), writeNote(5, 6, map[int64]int{50: 1})} {
		p := newPartition(0)
		p.restore(5, note)
		if p.next != 5 || len(p.known) > 0 {
			t.Errorf("%q: next is %d, and %v are open", note, p.next, p.known)
		}
	}
	if next, open, err := readNote(5, good); err != nil || next != 90 || len(open) != 2 || open[50] != 3 {
		t.Errorf("got %d, %v, %v", next, open, err)
	}
}

func FuzzNote(f *testing.F) {
	f.Add(int64(5), writeNote(5, 90, map[int64]int{7: 1, 50: 3}))
	f.Fuzz(func(t *testing.T, position int64, note string) {
		position &= 1<<40 - 1
		next, open, err := readNote(position, note)
		if err != nil {
			return
		}
		for offset := range open {
			if offset < position || offset >= next {
				t.Errorf("%d is not between %d and %d", offset, position, next)
			}
		}
	})
}
