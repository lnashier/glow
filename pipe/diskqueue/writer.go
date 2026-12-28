package diskqueue

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lnashier/glow/pipe"
)

// request is a call of Publish.
type request struct {
	records [][]byte
	size    int64
	done    chan error
}

// maxGroup is how many bytes are written with one sync, unless a single request is larger.
const maxGroup = 8 << 20

// write runs until the queue is closed. It is the only one that writes to the logs.
func (q *Queue) write() {
	for {
		select {
		case <-q.closing:
			return
		case <-q.tidy:
			q.clean(false)
		case r := <-q.requests:
			// Take the others that are waiting already, so that they share the sync
			group := []*request{r}
			size := r.size
		more:
			for size < maxGroup {
				select {
				case r := <-q.requests:
					group = append(group, r)
					size += r.size
				default:
					break more
				}
			}
			q.publish(group)
		}
	}
}

func (q *Queue) publish(group []*request) {
	var records [][]byte
	var size int64
	accepted := group[:0:0]
	cleaned := false
	for _, r := range group {
		if !q.fits(size + r.size) {
			if !cleaned {
				cleaned = true
				q.clean(true)
			}
			if !q.fits(size + r.size) {
				r.done <- fmt.Errorf("%w: limit is %d bytes", pipe.ErrQueueFull, q.maxBytes)
				continue
			}
		}
		accepted = append(accepted, r)
		records = append(records, r.records...)
		size += r.size
	}
	if len(records) == 0 {
		return
	}
	entries, err := q.append(records, nil)
	if err == nil {
		q.mu.Lock()
		for _, e := range entries {
			e.segment.keep(e)
		}
		q.add(entries...)
		q.mu.Unlock()
	}
	for _, r := range accepted {
		r.done <- err
	}
}

func (q *Queue) fits(size int64) bool {
	if q.maxBytes <= 0 {
		return true
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.segments) == 0 || q.active == nil {
		size += headerSize
	}
	return q.size()+size <= q.maxBytes
}

// append writes records as one group, and returns their entries when they are safe. The caller has to add these to the segment,
// before it does anything else with the queue. originals has the messages that these are
// copies of, or is nil.
func (q *Queue) append(records [][]byte, originals []*entry) ([]*entry, error) {
	q.mu.Lock()
	failure := q.failure
	if a := q.active; a != nil && a.size >= q.segmentSize {
		q.retire()
	}
	q.mu.Unlock()
	if failure != nil {
		return nil, failure
	}

	if q.active == nil {
		s, err := newSegment(q.fs, q.nextSeq, q.lastBase)
		if err != nil {
			return nil, q.failed(err, true)
		}
		q.lastBase = s.base
		q.mu.Lock()
		q.active = s
		q.segments = append(q.segments, s)
		q.mu.Unlock()
	}

	s := q.active
	entries := make([]*entry, len(records))
	size := 0
	for _, r := range records {
		size += len(r)
	}
	data := make([]byte, 0, size)
	for i, r := range records {
		e := &entry{segment: s, seq: q.nextSeq + uint64(i), offset: s.size + int64(len(data)), size: int64(len(r))}
		var original uint64
		if originals != nil {
			original = originals[i].seq
		}
		s.seal(r, q.nextGroup, i, e.seq, original)
		data = append(data, r...)
		entries[i] = e
	}
	if _, err := s.log.WriteAt(data, s.size); err != nil {
		// Remove what was written, so that the next group follows the last good one
		if undo := s.log.Truncate(s.size); undo != nil {
			return nil, q.failed(errors.Join(err, undo), false)
		}
		return nil, q.failed(err, true)
	}
	if err := s.log.Sync(); err != nil {
		// The system may have dropped the data, and the next sync could succeed without it
		return nil, q.failed(err, false)
	}
	q.nextSeq += uint64(len(records))
	q.nextGroup++

	q.mu.Lock()
	defer q.mu.Unlock()
	s.size += int64(len(data))
	s.count += uint64(len(records))
	return entries, nil
}

// failed returns the error for the caller of Publish. The queue can't be used anymore, unless the error is harmless, which means
// that the files are as they were before.
func (q *Queue) failed(err error, harmless bool) error {
	if harmless && diskFull(err) {
		return fmt.Errorf("%w: %w", pipe.ErrQueueFull, err)
	}
	err = fmt.Errorf("%w: %w", ErrFailed, err)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failure == nil {
		q.failure = err
	}
	q.wakeAll()
	return err
}

// retire ends the active segment, so that the next group starts a new one. The caller must hold the lock.
func (q *Queue) retire() {
	s := q.active
	q.active = nil
	switch {
	case len(s.live) == 0:
		q.drop(s)
	case s.mostlyDone():
		q.cleanUp()
	}
}

// clean frees space. If that is urgent, it does more work for less space.
func (q *Queue) clean(urgent bool) {
	q.mu.Lock()
	if q.failure != nil {
		q.mu.Unlock()
		return
	}
	if a := q.active; a != nil && urgent && a.liveBytes <= a.size/2 {
		q.retire()
	}
	var sparse []*segment
	for _, s := range slices.Clone(q.segments) {
		switch {
		case s == q.active:
		case len(s.live) == 0:
			q.drop(s)
			continue
		case s.mostlyDone(), urgent && s.liveBytes <= s.size/2:
			sparse = append(sparse, s)
			continue
		}
		if s.stateTooLarge() {
			_ = s.rewriteState() // or later
		}
	}
	q.mu.Unlock()

	for _, s := range sparse {
		if err := q.move(s); err != nil {
			return // or later
		}
	}
}

// move copies the messages of a segment to the end of the queue, and deletes the segment.
func (q *Queue) move(s *segment) error {
	q.mu.Lock()
	s.moving = true
	olds := entriesOf(s)
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		s.moving = false
	}()

	for len(olds) > 0 {
		var records [][]byte
		var size int64
		for _, e := range olds {
			if size > maxGroup {
				break
			}
			record := make([]byte, e.size)
			if _, err := s.log.ReadAt(record, e.offset); err != nil {
				return err
			}
			if _, ok := s.parse(record); !ok {
				// Don't give it a new checksum
				return &DamagedError{File: logName(s.base), Offset: e.offset, Bytes: e.size}
			}
			records = append(records, record)
			size += e.size
		}
		part := olds[:len(records)]
		olds = olds[len(records):]
		copies, err := q.append(records, part)
		if err != nil {
			return err
		}
		q.mu.Lock()
		for i, e := range part {
			q.replace(e, copies[i])
		}
		q.mu.Unlock()
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if len(s.damage) > 0 {
		if err := q.fs.rename(logName(s.base), logName(s.base)+damagedSuffix); err != nil {
			return err
		}
	}
	q.drop(s)
	return nil
}

// replace makes e use the copy instead of the original. Others may have e already, so it stays the same entry.
func (q *Queue) replace(e, c *entry) {
	delete(e.segment.live, e.seq)
	if e.done {
		// It was acknowledged meanwhile
		c.segment.note(stateAck, c.seq, 0)
		return
	}
	e.segment.liveBytes -= e.size
	e.segment.moved[e.seq] = true
	e.segment.note(stateMoved, e.seq, 0)
	e.segment, e.seq, e.offset = c.segment, c.seq, c.offset
	e.segment.keep(e)
	if e.attempts > 0 {
		e.segment.note(stateAttempt, e.seq, e.attempts)
	}
}

// recover reads the files that are there.
func (q *Queue) recover() error {
	names, err := q.fs.list()
	if err != nil {
		return err
	}
	var bases []uint64
	for _, name := range names {
		if strings.HasSuffix(name, tmpSuffix) {
			_ = q.fs.remove(name)
		}
		if base, ok := baseOf(name); ok {
			bases = append(bases, base)
		}
	}
	slices.Sort(bases)

	known := make(map[uint64]*entry) // all messages that are there, nil if they are done
	moved := make(map[uint64]bool)
	var copies []record
	for i, base := range bases {
		s, records, err := loadSegment(q.fs, base, i == len(bases)-1)
		if s != nil {
			q.segments = append(q.segments, s)
		}
		if err != nil {
			return err
		}
		if i > 0 {
			// The log before it must be complete
			if p := q.segments[i-1]; s.prev == p.base && len(s.damage) == 0 && p.base+p.count < s.base && len(p.damage) == 0 {
				p.damage = append(p.damage, &DamagedError{File: logName(p.base), Offset: p.size})
			}
		}
		for _, r := range records {
			known[r.seq] = s.live[r.seq]
			moved[r.seq] = s.moved[r.seq]
			if r.original != 0 {
				copies = append(copies, r)
			}
			q.nextGroup = max(q.nextGroup, r.group+1)
		}
		q.lastBase = base
		q.nextSeq = max(q.nextSeq, base+s.count)
		if len(s.damage) > 0 {
			q.nextSeq = max(q.nextSeq, base+s.count+1)
		}
	}

	for _, s := range q.segments {
		for _, d := range s.damage {
			if !q.skipDamaged {
				return d
			}
			if q.report != nil {
				q.report(d)
			}
		}
	}

	// The process ended while it was moving messages, so both are there
	for _, r := range copies {
		original, ok := known[r.original]
		if !ok || moved[r.original] {
			continue
		}
		c := known[r.seq]
		switch {
		case c == nil:
			// Either the copy is done, or it was moved again, and then the next copy counts
			if original != nil {
				q.finish(original, stateMoved)
				known[r.original] = nil
			}
		case original == nil:
			q.finish(c, stateAck)
			known[r.seq] = nil
		default:
			if original.attempts > c.attempts {
				c.attempts = original.attempts
				c.segment.note(stateAttempt, c.seq, c.attempts)
			}
			q.finish(original, stateMoved)
			known[r.original] = nil
		}
	}

	if n := len(q.segments); n > 0 && len(q.segments[n-1].damage) == 0 {
		q.active = q.segments[n-1]
	}
	for _, s := range slices.Clone(q.segments) {
		if len(s.damage) > 0 {
			if err := q.move(s); err != nil {
				return err
			}
			continue
		}
		if s != q.active && len(s.live) == 0 {
			q.drop(s)
		}
	}
	for _, s := range q.segments {
		q.ready = append(q.ready, entriesOf(s)...)
	}
	// State without a log
	for _, name := range names {
		if number, ok := strings.CutSuffix(name, stateSuffix); ok {
			base, ok := baseOf(number + logSuffix)
			if ok && !slices.ContainsFunc(q.segments, func(s *segment) bool { return s.base == base }) {
				_ = q.fs.remove(name)
			}
		}
	}
	q.cleanUp()
	return nil
}

// finish removes a message that is done or has a copy, while the queue is being opened.
func (q *Queue) finish(e *entry, kind byte) {
	if kind == stateMoved {
		e.segment.moved[e.seq] = true
	}
	e.segment.note(kind, e.seq, 0)
	delete(e.segment.live, e.seq)
	e.segment.liveBytes -= e.size
}
