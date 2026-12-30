package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

const (
	// Kafka waits so long for all processes to join after one has come or gone.
	mostJoin = 30 * time.Second
	// What is done is stored so often. After a crash, what was done since then is done again.
	storeEvery = 50 * time.Millisecond
	// The client gets so much with one call.
	mostRecords, mostBytes = 250, 10 << 20
	// A topic may just have been created, and not all brokers know it yet.
	mostMissing = 10 * time.Second
	// While Kafka is down, the log tells it so often.
	logEvery = 5 * time.Second
)

// member is this process as a member of the group. It joins with the first call of Receive. It leaves when there is no call anymore, and
// no message is in progress, so usually with the last Ack or Release of a run. Then others take over at once.
//
// Kafka gives it some of the partitions, and takes them back when others join.
type member struct {
	q      *Queue
	client *kgo.Client
	stop   context.CancelFunc
	tasks  sync.WaitGroup

	storing sync.Mutex // one call at a time stores positions, and the last one must not overtake the others

	mu        sync.Mutex // held only briefly, guards the fields below and all partitions
	owned     map[int32]*owned
	ready     []*record     // counted, and that is stored, so they can go into the pipeline
	receivers int           // number of calls of Receive
	left      bool          // nobody needs this member anymore
	err       error         // why it can't go on
	changed   chan struct{} // closed when any of this has changed

	// The clock, see watch
	alive   time.Time // when the last heartbeat with an answer was sent
	joining bool      // waiting for the others to join
	cutOff  bool
}

// owned is a partition of this process.
type owned struct {
	*partition
	taken  context.Context // done when the messages don't belong to this process anymore
	lose   context.CancelFunc
	moving bool // it goes to another process, so nothing more is handed out
	paused bool
}

// join returns the member, for one more call of Receive.
func (q *Queue) join() (*member, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if m := q.member; m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.receivers++
		m.notify()
		return m, nil
	}

	m := &member{q: q, receivers: 1, owned: make(map[int32]*owned), changed: make(chan struct{}), alive: time.Now()}
	client, err := kgo.NewClient(append(slices.Clone(q.opt),
		kgo.ConsumerGroup(q.group),
		kgo.ConsumeTopics(q.topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), // a new group begins with the oldest message
		kgo.DisableAutoCommit(),
		kgo.SessionTimeout(q.session),
		kgo.HeartbeatInterval(q.session/10), // so that a few can get lost
		kgo.RebalanceTimeout(mostJoin),
		kgo.FetchMaxBytes(mostBytes),
		kgo.FetchMaxWait(500*time.Millisecond),
		kgo.KeepRetryableFetchErrors(), // a missing topic is one of them
		kgo.OnPartitionsAssigned(m.assigned),
		kgo.OnOffsetsFetched(m.restore),
		kgo.OnPartitionsRevoked(m.revoked),
		kgo.OnPartitionsLost(m.lost),
		kgo.WithHooks(pulse{m}),
	)...)
	if err != nil {
		return nil, err
	}
	m.client = client
	ctx, stop := context.WithCancel(context.Background())
	m.stop = stop
	fetched := make(chan []*kgo.Record)
	m.tasks.Go(func() { m.fetch(ctx, fetched) })
	m.tasks.Go(func() { m.feed(ctx, fetched) })
	m.tasks.Go(func() { m.watch(ctx) })
	m.tasks.Go(func() {
		for wait(ctx, nil, storeEvery) {
			m.store(ctx, nil)
		}
	})
	q.member = m
	return m, nil
}

// leave is called at the end of Receive.
func (m *member) leave() {
	m.mu.Lock()
	m.receivers--
	m.notify()
	m.mu.Unlock()
	_ = m.leaveIfDone()
}

// leaveIfDone leaves the group if nobody needs the member anymore. The next one can join only after that.
func (m *member) leaveIfDone() error {
	m.mu.Lock()
	needed := m.needed()
	m.mu.Unlock()
	if needed {
		return nil // the usual case, it doesn't need the other lock
	}
	m.q.mu.Lock()
	defer m.q.mu.Unlock()
	m.mu.Lock()
	if m.needed() || m.left {
		m.mu.Unlock()
		return nil
	}
	m.left = true
	m.mu.Unlock()
	m.q.member = nil

	m.stop()
	m.tasks.Wait()
	m.mu.Lock()
	m.ready = nil
	for _, p := range m.owned {
		p.withdraw()
	}
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := m.store(ctx, nil)
	_ = m.client.LeaveGroupContext(ctx) // otherwise, Kafka notices it after the session
	m.client.Close()
	return err
}

// needed must be called with the lock.
func (m *member) needed() bool {
	if m.receivers > 0 {
		return true
	}
	for _, p := range m.owned {
		if p.out > 0 {
			return true
		}
	}
	return false
}

// notify wakes up everybody who waits for a change. The caller must hold the lock.
func (m *member) notify() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// take waits for the next message. It returns nil if ctx is done, or with an error if there can't be any.
func (m *member) take(ctx context.Context) (*record, context.Context, error) {
	for {
		m.mu.Lock()
		if m.err != nil || ctx.Err() != nil {
			defer m.mu.Unlock()
			if ctx.Err() != nil {
				return nil, nil, nil // told to stop, which is not an error
			}
			return nil, nil, m.err
		}
		if len(m.ready) > 0 && !m.cutOff {
			rec := m.ready[0]
			m.ready = m.ready[1:]
			rec.part.handOut(rec)
			if len(m.ready) == 0 {
				m.notify()
			}
			taken := m.owned[rec.part.id].taken
			m.mu.Unlock()
			return rec, taken, nil
		}
		changed := m.changed
		m.mu.Unlock()
		wait(ctx, changed, time.Hour)
	}
}

// settle is called when the pipeline is done with the message. It doesn't wait until that is stored: the position can't move beyond a
// message that is still in progress, and that can take forever.
func (m *member) settle(rec *record, back *pipe.Redelivery) error {
	m.mu.Lock()
	p := m.owned[rec.part.id]
	if p == nil || p.partition != rec.part {
		m.mu.Unlock()
		_ = m.leaveIfDone()
		return errTaken
	}
	if back == nil {
		p.done(rec)
	} else {
		p.giveBack(rec, time.Now().Add(back.After), back.Uncounted)
	}
	m.notify()
	m.mu.Unlock()
	return m.leaveIfDone() // the last one waits until everything is stored
}

// fetch gets messages from Kafka, and finds out if something is wrong.
func (m *member) fetch(ctx context.Context, fetched chan<- []*kgo.Record) {
	var missing, logged time.Time
	for {
		f := m.client.PollRecords(ctx, mostRecords)
		if ctx.Err() != nil || f.IsClientClosed() {
			return
		}
		if records := f.Records(); len(records) > 0 {
			missing = time.Time{}
			select {
			case fetched <- records:
			case <-ctx.Done():
				return
			}
		}
		for _, e := range f.Errors() {
			switch {
			case errors.Is(e.Err, kerr.UnknownTopicOrPartition), errors.Is(e.Err, kerr.UnknownTopicID):
				if missing.IsZero() {
					missing = time.Now()
				}
				if time.Since(missing) < mostMissing {
					continue
				}
			case isTemporary(e.Err):
				if time.Since(logged) > logEvery {
					logged = time.Now()
					slog.Warn("can't receive messages, trying again", "queue", m.q, "err", e.Err)
				}
				continue
			}
			m.mu.Lock()
			m.err = fmt.Errorf("receive from %s: %w", m.q, e.Err)
			m.notify()
			m.mu.Unlock()
			return
		}
		if len(f.Errors()) > 0 {
			wait(ctx, nil, 100*time.Millisecond)
		}
	}
}

// isTemporary reports whether trying again can help. Errors of the network are, and Kafka tells it for its own ones.
func isTemporary(err error) bool {
	e, ok := errors.AsType[*kerr.Error](err)
	return !ok || kerr.IsRetriable(e) || errors.Is(err, kerr.UnknownMemberID) || errors.Is(err, kerr.IllegalGeneration) || errors.Is(err, kerr.RebalanceInProgress)
}

// feed prepares messages for the pipeline: new ones, and ones that are due again. Their delivery is counted, and that is stored before
// they go into the pipeline. So a message that crashes the process is counted.
func (m *member) feed(ctx context.Context, fetched <-chan []*kgo.Record) {
	for ctx.Err() == nil {
		var batch []*record
		next := time.Hour
		now := time.Now()
		m.mu.Lock()
		for _, p := range m.owned {
			if p.moving {
				continue
			}
			due, again := p.wake(now)
			batch, next = append(batch, due...), min(next, again)
			m.pause(p)
		}
		in := fetched
		if len(m.ready) > 0 || m.receivers == 0 {
			in = nil // there is enough
		}
		changed := m.changed
		m.mu.Unlock()

		if len(batch) == 0 {
			timer := time.NewTimer(next)
			select {
			case <-ctx.Done():
			case <-changed:
			case <-timer.C:
			case records := <-in:
				m.mu.Lock()
				for _, r := range records {
					if p := m.owned[r.Partition]; p != nil && !p.moving {
						if rec := p.receive(r); rec != nil {
							batch = append(batch, rec)
						}
					}
				}
				m.mu.Unlock()
			}
			timer.Stop()
		}
		if len(batch) == 0 {
			continue
		}
		for ctx.Err() == nil && m.store(ctx, nil) != nil {
			wait(ctx, nil, 100*time.Millisecond)
		}
		m.mu.Lock()
		for _, rec := range batch {
			// The partition can be gone by now
			if p := m.owned[rec.part.id]; p != nil && p.partition == rec.part && !p.moving {
				m.ready = append(m.ready, rec)
			}
		}
		m.notify()
		m.mu.Unlock()
	}
}

// pause stops or starts to get messages of the partition. The caller must hold the lock.
func (m *member) pause(p *owned) {
	full := p.full()
	if full == p.paused {
		return
	}
	p.paused = full
	one := map[string][]int32{m.q.topic: {p.id}}
	if full {
		m.client.PauseFetchPartitions(one)
	} else {
		m.client.ResumeFetchPartitions(one)
	}
}

// store stores what has changed in the partitions with the IDs, or in all of them if there are none. It is not given up when ctx is
// done, as nobody would know then if it has worked.
func (m *member) store(ctx context.Context, ids []int32) (err error) {
	m.storing.Lock()
	defer m.storing.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	positions := make(map[int32]kgo.EpochOffset)
	notes := make(map[int32]string)
	stored := make(map[int32]*partition)
	m.mu.Lock()
	for id, p := range m.owned {
		if p.changed && (ids == nil || slices.Contains(ids, id)) {
			position, note := p.snapshot()
			positions[id], notes[id], stored[id] = kgo.EpochOffset{Epoch: -1, Offset: position}, note, p.partition
			p.changed = false
		}
	}
	m.mu.Unlock()
	if len(positions) == 0 {
		return nil
	}

	ctx = kgo.PreCommitFnContext(ctx, func(r *kmsg.OffsetCommitRequest) error {
		for _, t := range r.Topics {
			for i := range t.Partitions {
				t.Partitions[i].Metadata = new(notes[t.Partitions[i].Partition])
			}
		}
		return nil
	})
	m.client.CommitOffsetsSync(ctx, map[string]map[int32]kgo.EpochOffset{m.q.topic: positions},
		func(_ *kgo.Client, _ *kmsg.OffsetCommitRequest, r *kmsg.OffsetCommitResponse, e error) {
			if err = e; r == nil {
				return
			}
			for _, t := range r.Topics {
				for _, p := range t.Partitions {
					if e := kerr.ErrorForCode(p.ErrorCode); e != nil {
						err = errors.Join(err, fmt.Errorf("partition %d: %w", p.Partition, e))
					}
				}
			}
		})
	if err == nil {
		return nil
	}
	err = fmt.Errorf("store the position: %w", err)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range stored {
		p.changed = true // the next call tries again
	}
	return err
}

// assigned is called when Kafka has given more partitions to this process.
func (m *member) assigned(_ context.Context, _ *kgo.Client, all map[string][]int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range all[m.q.topic] {
		p := &owned{partition: newPartition(id)}
		p.taken, p.lose = context.WithCancel(context.Background())
		m.owned[id] = p
	}
	m.alive = time.Now()
}

// restore is called after assigned, with the positions and the notes that were stored, and before the first message arrives.
func (m *member) restore(_ context.Context, _ *kgo.Client, r *kmsg.OffsetFetchResponse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	one := func(topic string, id int32, position int64, note *string) {
		if p := m.owned[id]; topic == m.q.topic && p != nil && p.next < 0 {
			var text string
			if note != nil {
				text = *note
			}
			p.restore(position, text)
		}
	}
	// It depends on the version of Kafka where they are
	for _, t := range r.Topics {
		for _, p := range t.Partitions {
			one(t.Topic, p.Partition, p.Offset, p.Metadata)
		}
	}
	for _, g := range r.Groups {
		for _, t := range g.Topics {
			for _, p := range t.Partitions {
				one(t.Topic, p.Partition, p.Offset, p.Metadata)
			}
		}
	}
	return nil
}

// revoked is called when partitions go to another process, and when this one leaves. The other one gets them when this has returned.
func (m *member) revoked(ctx context.Context, _ *kgo.Client, all map[string][]int32) {
	ids := all[m.q.topic]
	drained := time.Now().Add(m.q.drain)
	limit := time.Now().Add(mostJoin) // Kafka doesn't wait any longer
	for {
		m.mu.Lock()
		out := 0
		for _, id := range ids {
			if p := m.owned[id]; p != nil {
				if !p.moving {
					p.moving = true
					p.withdraw()
				}
				if !time.Now().Before(drained) {
					p.lose()
				}
				out += p.out
			}
		}
		m.ready = slices.DeleteFunc(m.ready, func(rec *record) bool { return slices.Contains(ids, rec.part.id) })
		changed := m.changed
		m.mu.Unlock()
		if out == 0 || !time.Now().Before(limit) {
			break
		}
		next := time.Until(drained)
		if next <= 0 {
			next = time.Until(limit)
		}
		wait(ctx, changed, next)
	}
	if err := m.store(ctx, ids); err != nil {
		slog.Warn("can't store what is done, it is done again", "queue", m.q, "partitions", ids, "err", err)
	}
	m.drop(ids)
}

// lost is called when this process doesn't belong to the group anymore. Others may have the partitions already.
func (m *member) lost(_ context.Context, _ *kgo.Client, all map[string][]int32) {
	if ids := all[m.q.topic]; len(ids) > 0 {
		slog.Warn("partitions were taken away", "queue", m.q, "partitions", ids)
		m.drop(ids)
	}
}

func (m *member) drop(ids []int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		if p := m.owned[id]; p != nil {
			p.lose()
			delete(m.owned, id)
		}
	}
	m.ready = slices.DeleteFunc(m.ready, func(rec *record) bool { return slices.Contains(ids, rec.part.id) })
	m.notify()
}

// watch notices when this process is cut off from Kafka. After the session, Kafka gives the partitions to others, and can't tell it. The
// client finds out only when it is connected again, and until then, two processes would work on the same keys.
func (m *member) watch(ctx context.Context) {
	for wait(ctx, nil, m.q.session/20) {
		m.mu.Lock()
		limit := m.q.session * 3 / 4
		if m.joining {
			limit += mostJoin // there are no heartbeats meanwhile
		}
		if cutOff := time.Since(m.alive) > limit && len(m.owned) > 0; cutOff != m.cutOff {
			m.cutOff = cutOff
			for _, p := range m.owned {
				if cutOff {
					p.lose()
				} else if !p.moving {
					p.taken, p.lose = context.WithCancel(context.Background()) // it was in time, they are still ours
				}
			}
			if cutOff {
				slog.Warn("no answer from Kafka, others may have the messages soon", "queue", m.q)
			}
			m.notify()
		}
		m.mu.Unlock()
	}
}

// pulse sees the calls of the client, to know when the last heartbeat has got through.
type pulse struct{ m *member }

const joinGroup, heartbeat = 11, 12 // the numbers of these calls

// OnBrokerWrite is called when a request was sent.
func (p pulse) OnBrokerWrite(_ kgo.BrokerMetadata, key int16, _ int, _, _ time.Duration, err error) {
	if key == joinGroup && err == nil {
		p.m.mu.Lock()
		defer p.m.mu.Unlock()
		p.m.joining = true
	}
}

// OnBrokerE2E is called when a request was answered, or has failed.
func (p pulse) OnBrokerE2E(_ kgo.BrokerMetadata, key int16, e kgo.BrokerE2E) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if key == joinGroup {
		p.m.joining = false
	}
	switch {
	case e.Err() != nil:
	case key == joinGroup:
		p.m.alive = time.Now() // the session begins when all have joined
	case key == heartbeat:
		p.m.alive = time.Now().Add(-e.DurationE2E()) // when it was sent, to be on the safe side
	}
}

// wait returns when changed is closed or the time is up, and false if ctx is done.
func wait(ctx context.Context, changed <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-changed:
	case <-timer.C:
	}
	return true
}
