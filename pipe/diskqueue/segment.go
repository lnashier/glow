package diskqueue

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lnashier/glow/pipe"
)

// A segment is a pair of files, named after the number of the first message in it:
//
//   - the log, with the messages. It only grows, and data is synced before anyone relies on it.
//   - the state, which tells what has happened to the messages. It is not synced. What gets lost is done again.
//
// All numbers are little-endian. The log starts with a header:
//
//	magic [8]byte | salt [8]byte | base uint64 | base of the segment before uint64 | checksum uint32 | zero [4]byte
//
// Then there is a record for each message:
//
//	magic uint32 | checksum uint32 | length of payload uint32 | index in group uint32 |
//	group uint64 | number uint64 | number of the original, if this is a copy, uint64 | payload
//
// Messages written with one sync are a group. As a group is written only after the one before it is synced, everything before
// the last group must be intact.
//
// The state has records of a fixed size, so a bad one can be skipped:
//
//	kind byte | number uint64 | attempts uint32 | checksum uint32
//
// Checksums include the salt, which is random. So a message that contains a copy of a log can't be mistaken for its records, and
// neither can the state of an older segment with the same name.
type segment struct {
	base  uint64
	prev  uint64 // base of the segment that was written before
	salt  []byte
	count uint64 // number of messages, including the ones that are done
	size  int64
	log   file

	state     file // nil until there is something to write
	stateSize int64
	unsaved   []byte // state that could not be written yet
	fs        fsys

	live      map[uint64]*entry
	liveBytes int64
	moved     map[uint64]bool // messages that have a copy
	damage    []*DamagedError

	readers int
	moving  bool // set while its messages are copied. It must stay until the copies know which messages are done
	dead    bool // set when it is not a part of the queue anymore
}

const (
	headerSize   = 40
	recordHeader = 40
	stateSize    = 17
	maxRecord    = 1 << 30

	stateAck     = 1
	stateAttempt = 2
	stateMoved   = 3 // there is a copy, and that one counts

	logSuffix, stateSuffix, tmpSuffix, damagedSuffix = ".log", ".state", ".tmp", ".damaged"
)

var (
	fileMagic   = []byte("GLOWQUE1")
	recordMagic = []byte{0xF1, 'g', 'l', 0x9D}
	castagnoli  = crc32.MakeTable(crc32.Castagnoli)
	le          = binary.LittleEndian
)

func logName(base uint64) string   { return fmt.Sprintf("%020d%s", base, logSuffix) }
func stateName(base uint64) string { return fmt.Sprintf("%020d%s", base, stateSuffix) }

// baseOf returns the number in the name of a log.
func baseOf(name string) (uint64, bool) {
	number, ok := strings.CutSuffix(name, logSuffix)
	if !ok || len(number) != 20 {
		return 0, false
	}
	base, err := strconv.ParseUint(number, 10, 64)
	return base, err == nil
}

func checksum(salt, data []byte) uint32 {
	return crc32.Update(crc32.Checksum(salt, castagnoli), castagnoli, data)
}

// encode returns the record of a message. The writer fills in the header.
func encode(m pipe.Message) []byte {
	if m.ID == "" {
		m.ID = rand.Text()
	}
	size := recordHeader + 4*binary.MaxVarintLen64 + len(m.ID) + len(m.Key) + len(m.Body)
	for k, v := range m.Headers {
		size += 2*binary.MaxVarintLen64 + len(k) + len(v)
	}
	b := make([]byte, recordHeader, size)
	text := func(s string) {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	text(m.ID)
	text(m.Key)
	b = binary.AppendUvarint(b, uint64(len(m.Headers)))
	for _, k := range slices.Sorted(maps.Keys(m.Headers)) {
		text(k)
		text(m.Headers[k])
	}
	return append(b, m.Body...)
}

var errPayload = errors.New("bad payload")

func decode(b []byte) (m pipe.Message, err error) {
	number := func() uint64 {
		n, size := binary.Uvarint(b)
		if size <= 0 {
			err, b = errPayload, nil
			return 0
		}
		b = b[size:]
		return n
	}
	text := func() string {
		n := number()
		if n > uint64(len(b)) {
			err, b = errPayload, nil
			return ""
		}
		s := string(b[:n])
		b = b[n:]
		return s
	}
	m.ID, m.Key = text(), text()
	if n := number(); n > 0 && err == nil {
		m.Headers = make(map[string]string)
		for ; n > 0 && err == nil; n-- {
			k := text()
			m.Headers[k] = text()
		}
	}
	m.Body = b
	return m, err
}

// seal fills in the header of a record.
func (s *segment) seal(record []byte, group uint64, index int, seq, original uint64) {
	copy(record, recordMagic)
	le.PutUint32(record[8:], uint32(len(record)-recordHeader))
	le.PutUint32(record[12:], uint32(index))
	le.PutUint64(record[16:], group)
	le.PutUint64(record[24:], seq)
	le.PutUint64(record[32:], original)
	le.PutUint32(record[4:], checksum(s.salt, record[8:]))
}

// record is what the header of a record says.
type record struct {
	offset, size         int64
	index                uint32
	group, seq, original uint64
}

// parse returns the record at the beginning of data, and false if there is none.
func (s *segment) parse(data []byte) (record, bool) {
	if len(data) < recordHeader || !bytes.HasPrefix(data, recordMagic) {
		return record{}, false
	}
	size := recordHeader + int64(le.Uint32(data[8:]))
	if size > int64(len(data)) || checksum(s.salt, data[8:size]) != le.Uint32(data[4:]) {
		return record{}, false
	}
	return record{
		size:     size,
		index:    le.Uint32(data[12:]),
		group:    le.Uint64(data[16:]),
		seq:      le.Uint64(data[24:]),
		original: le.Uint64(data[32:]),
	}, true
}

// scan returns all records that can be read, and the parts between them that can't.
func (s *segment) scan(data []byte) (records []record, holes []*DamagedError) {
	offset := int64(headerSize)
	for offset < int64(len(data)) {
		if r, ok := s.parse(data[offset:]); ok {
			r.offset = offset
			records = append(records, r)
			offset += r.size
			continue
		}
		// Look for the next one
		next := offset + 1
		for {
			i := bytes.Index(data[next:], recordMagic)
			if i < 0 {
				next = int64(len(data))
				break
			}
			next += int64(i)
			if _, ok := s.parse(data[next:]); ok {
				break
			}
			next++
		}
		holes = append(holes, &DamagedError{File: logName(s.base), Offset: offset, Bytes: next - offset})
		offset = next
	}
	return records, holes
}

// newSegment creates the files of a segment. The header is safe before the log gets its name.
func newSegment(fs fsys, base, prev uint64) (_ *segment, err error) {
	s := &segment{fs: fs, base: base, prev: prev, salt: make([]byte, 8), size: headerSize,
		live: make(map[uint64]*entry), moved: make(map[uint64]bool)}
	_, _ = rand.Read(s.salt)
	header := make([]byte, headerSize)
	copy(header, fileMagic)
	copy(header[8:], s.salt)
	le.PutUint64(header[16:], base)
	le.PutUint64(header[24:], prev)
	le.PutUint32(header[32:], checksum(nil, header[:32]))

	tmp := logName(base) + tmpSuffix
	if s.log, err = fs.open(tmp, true); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.close()
			_ = fs.remove(tmp)
		}
	}()
	if _, err = s.log.WriteAt(header, 0); err != nil {
		return nil, err
	}
	if err = s.log.Sync(); err != nil {
		return nil, err
	}
	// It would belong to an older segment
	_ = fs.remove(stateName(base))
	if err = fs.rename(tmp, logName(base)); err != nil {
		return nil, err
	}
	if err = fs.syncDir(); err != nil {
		_ = fs.remove(logName(base))
		return nil, err
	}
	return s, nil
}

// loadSegment reads the files of a segment. It returns the messages that are not done, and the numbers of all that are there.
// last tells that it may end with a group that was not synced.
func loadSegment(fs fsys, base uint64, last bool) (s *segment, records []record, err error) {
	s = &segment{fs: fs, base: base, live: make(map[uint64]*entry), moved: make(map[uint64]bool)}
	name := logName(base)
	data, err := fs.read(name)
	if err != nil {
		return nil, nil, err
	}
	s.size = int64(len(data))
	if len(data) < headerSize || !bytes.HasPrefix(data, fileMagic) || checksum(nil, data[:32]) != le.Uint32(data[32:]) || le.Uint64(data[16:]) != base {
		s.damage = []*DamagedError{{File: name, Bytes: s.size}}
		return s, nil, nil
	}
	s.salt = bytes.Clone(data[8:16])
	s.prev = le.Uint64(data[24:])
	if s.log, err = fs.open(name, false); err != nil {
		return nil, nil, err
	}

	records, holes := s.scan(data)
	if last && len(holes) > 0 && s.onlyLastGroup(records, holes[0].Offset) {
		// Nobody was told that these messages are safe
		end := holes[0].Offset
		records = slices.DeleteFunc(records, func(r record) bool { return r.offset > end })
		holes = nil
		s.size = end
		if err := s.log.Truncate(end); err != nil {
			return s, nil, err
		}
		if err := s.log.Sync(); err != nil {
			return s, nil, err
		}
	}
	s.damage = holes
	for _, r := range records {
		s.live[r.seq] = &entry{segment: s, seq: r.seq, offset: r.offset, size: r.size}
		s.liveBytes += r.size
		s.count = max(s.count, r.seq-base+1)
	}
	return s, records, s.loadState()
}

// onlyLastGroup reports whether all missing messages belong to the last group, if the first bad record is at the offset.
func (s *segment) onlyLastGroup(records []record, bad int64) bool {
	if len(records) == 0 {
		return true
	}
	// The last one that can be read is in the last group, unless that one is missing completely
	end := records[len(records)-1]
	if end.offset < bad {
		return true
	}
	next := s.base // number of the first missing message
	for _, r := range records {
		if r.offset < bad {
			next = r.seq + 1
		}
	}
	return next >= end.seq-uint64(end.index)
}

func (s *segment) loadState() error {
	name := stateName(s.base)
	data, err := s.fs.read(name)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if s.state, err = s.fs.open(name, false); err != nil {
		return err
	}
	for ; len(data) >= stateSize; data = data[stateSize:] {
		s.stateSize += stateSize
		if checksum(s.salt, data[:13]) != le.Uint32(data[13:]) {
			continue
		}
		e, ok := s.live[le.Uint64(data[1:])]
		if !ok {
			continue
		}
		switch data[0] {
		case stateAck, stateMoved:
			delete(s.live, e.seq)
			s.liveBytes -= e.size
			if data[0] == stateMoved {
				s.moved[e.seq] = true
			}
		case stateAttempt:
			e.attempts = le.Uint32(data[9:])
		}
	}
	return nil
}

// read returns the message at the offset.
func (s *segment) read(offset, size int64) (pipe.Message, error) {
	data := make([]byte, size)
	if _, err := s.log.ReadAt(data, offset); err != nil {
		return pipe.Message{}, fmt.Errorf("read %s: %w", logName(s.base), err)
	}
	if _, ok := s.parse(data); !ok {
		return pipe.Message{}, &DamagedError{File: logName(s.base), Offset: offset, Bytes: size}
	}
	return decode(data[recordHeader:])
}

func (s *segment) appendState(b []byte, kind byte, seq uint64, attempts uint32) []byte {
	start := len(b)
	b = append(b, kind)
	b = le.AppendUint64(b, seq)
	b = le.AppendUint32(b, attempts)
	return le.AppendUint32(b, checksum(s.salt, b[start:]))
}

// note adds a record to the state.
func (s *segment) note(kind byte, seq uint64, attempts uint32) {
	s.unsaved = s.appendState(s.unsaved, kind, seq, attempts)
	_ = s.saveState()
}

func (s *segment) saveState() error {
	if len(s.unsaved) == 0 {
		return nil
	}
	if s.state == nil {
		f, err := s.fs.open(stateName(s.base), true)
		if err != nil {
			return err
		}
		s.state = f
	}
	if _, err := s.state.WriteAt(s.unsaved, s.stateSize); err != nil {
		return err
	}
	s.stateSize += int64(len(s.unsaved))
	s.unsaved = s.unsaved[:0]
	return nil
}

func (s *segment) syncState() error {
	if err := s.saveState(); err != nil || s.state == nil {
		return err
	}
	return s.state.Sync()
}

// stateTooLarge reports whether the state has much more records than messages, because some were delivered again and again.
func (s *segment) stateTooLarge() bool {
	return s.stateSize+int64(len(s.unsaved)) > 64<<10+8*stateSize*int64(s.count)
}

// rewriteState replaces the state by a short one.
func (s *segment) rewriteState() error {
	var b []byte
	for seq := s.base; seq < s.base+s.count; seq++ {
		if s.moved[seq] {
			b = s.appendState(b, stateMoved, seq, 0)
		} else if e, ok := s.live[seq]; !ok {
			b = s.appendState(b, stateAck, seq, 0)
		} else if e.attempts > 0 {
			b = s.appendState(b, stateAttempt, seq, e.attempts)
		}
	}
	tmp := stateName(s.base) + tmpSuffix
	_ = s.fs.remove(tmp)
	f, err := s.fs.open(tmp, true)
	if err != nil {
		return err
	}
	if _, err = f.WriteAt(b, 0); err == nil {
		err = f.Sync()
	}
	if err != nil {
		_ = f.Close()
		_ = s.fs.remove(tmp)
		return err
	}
	// Not every system can replace a file that is open
	if s.state != nil {
		_ = s.state.Close()
	}
	if err := s.fs.rename(tmp, stateName(s.base)); err != nil {
		_ = f.Close()
		_ = s.fs.remove(tmp)
		// Write all of it to a new file the next time
		s.state, s.stateSize, s.unsaved = nil, 0, b
		return err
	}
	s.state, s.stateSize, s.unsaved = f, int64(len(b)), nil
	return nil
}

// keep adds a message that is not done.
func (s *segment) keep(e *entry) {
	s.live[e.seq] = e
	s.liveBytes += e.size
}

// mostlyDone reports whether it is worth to copy the messages that are left, to get rid of the segment.
func (s *segment) mostlyDone() bool {
	return s.liveBytes < s.size/4
}

func (s *segment) close() {
	if s.log != nil {
		_ = s.log.Close()
	}
	if s.state != nil {
		_ = s.state.Close()
	}
}
