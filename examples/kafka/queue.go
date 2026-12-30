package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Queue is a topic in Kafka, read by one consumer group. It keeps messages with the same key in one process at a time.
//
// What happens while it receives is in member.go, and what is known about each message in state.go.
type Queue struct {
	brokers      []string
	topic, group string
	session      time.Duration
	opt          []kgo.Opt
	producer     *kgo.Client

	// How long messages in progress may take when their partition moves to another process. Then their context is done.
	drain time.Duration

	mu     sync.Mutex // held while a member joins or leaves
	member *member    // nil if this process doesn't belong to the group
}

var _ pipe.KeyedQueue = (*Queue)(nil) // the compiler tells what is missing

const (
	defaultSession = 10 * time.Second
	// The client tries for so long to publish a message.
	mostPublish = 20 * time.Second

	// idHeader has the ID of the message. Names that start with glow- are reserved, so no other header has this one.
	idHeader = "glow-id"
)

var (
	errSession = errors.New("the session must be at least a second")
	errTaken   = errors.New("the partition of the message belongs to another process now, and the message is delivered again")
)

// NewQueue returns the queue for the topic. It doesn't connect. Processes with the same group share the messages, and each topic needs a
// group of its own.
//
// When a process crashes, others get its messages after the session, 10 seconds if it is zero. By default, Kafka accepts 6 seconds or
// more. The options are for both clients, for example to sign in.
func NewQueue(brokers []string, topic, group string, session time.Duration, opt ...kgo.Opt) (*Queue, error) {
	if session == 0 {
		session = defaultSession
	}
	if session < time.Second {
		return nil, errSession
	}
	q := &Queue{brokers: brokers, topic: topic, group: group, session: session, drain: 5 * time.Second}
	q.opt = append([]kgo.Opt{kgo.SeedBrokers(brokers...)}, opt...)
	var err error
	q.producer, err = kgo.NewClient(append(slices.Clone(q.opt),
		kgo.DefaultProduceTopic(topic),
		kgo.RecordDeliveryTimeout(mostPublish),
		kgo.RecordPartitioner(byKeyOrID{kgo.StickyKeyPartitioner(nil)}),
	)...)
	return q, err
}

// Close ends the connection that Publish uses. Call it after Run has returned.
func (q *Queue) Close() { q.producer.Close() }

// KeepsKeys returns true. A key is always in the same partition, and a partition belongs to one process.
func (q *Queue) KeepsKeys() bool { return true }

// Publish returns nil when Kafka has stored all the messages. Otherwise, the error tells which ones are not stored. The client tries
// again by itself.
func (q *Queue) Publish(ctx context.Context, messages ...pipe.Message) error {
	places := make(map[*kgo.Record]int, len(messages))
	records := make([]*kgo.Record, len(messages))
	for i, m := range messages {
		records[i] = pack(m)
		places[records[i]] = i
	}
	errs := make([]error, len(messages))
	for _, r := range q.producer.ProduceSync(ctx, records...) {
		err := r.Err
		if errors.Is(err, kerr.MessageTooLarge) {
			err = pipe.Permanent(err) // trying again can't help
		}
		errs[places[r.Record]] = err
	}
	return pipe.NewPublishError(errs) // nil if all the errors are nil
}

// Receive delivers messages until ctx is done. All calls at the same time share one member of the group.
//
// While Kafka can't be reached, it waits, and that is in the log. Errors that don't pass, such as a missing topic, are returned.
func (q *Queue) Receive(ctx context.Context, emit func(pipe.Delivery[pipe.Message]) bool) error {
	m, err := q.join()
	if err != nil {
		return err
	}
	defer m.leave()
	for {
		rec, taken, err := m.take(ctx)
		if rec == nil {
			return err
		}
		if !emit(pipe.Delivery[pipe.Message]{
			Item:    unpack(rec.Record),
			ID:      idOf(rec.Record),
			Attempt: rec.deliveries,
			Ack:     func(context.Context) error { return m.settle(rec, nil) },
			Release: func(_ context.Context, r pipe.Redelivery) error { return m.settle(rec, &r) },
			Context: taken,
		}) {
			_ = m.settle(rec, &pipe.Redelivery{Uncounted: true}) // it still belongs to the queue
			return nil
		}
	}
}

// pack makes a normal record, so that other programs can read it, too. The client keeps the body until it is sent, and possibly longer
// than this call takes if ctx is done, so it needs a copy.
func pack(m pipe.Message) *kgo.Record {
	if m.ID == "" {
		m.ID = rand.Text()
	}
	r := &kgo.Record{Value: slices.Clone(m.Body), Headers: []kgo.RecordHeader{{Key: idHeader, Value: []byte(m.ID)}}}
	if m.Key != "" {
		r.Key = []byte(m.Key)
	}
	for name, value := range m.Headers {
		r.Headers = append(r.Headers, kgo.RecordHeader{Key: name, Value: []byte(value)})
	}
	return r
}

func unpack(r *kgo.Record) pipe.Message {
	m := pipe.Message{ID: idOf(r), Key: string(r.Key), Headers: make(map[string]string), Body: slices.Clone(r.Value)}
	for _, h := range r.Headers {
		if h.Key != idHeader {
			m.Headers[h.Key] = string(h.Value)
		}
	}
	return m
}

// idOf returns the ID of the message. If another program has written it, that is its place in Kafka.
func idOf(r *kgo.Record) string {
	for _, h := range r.Headers {
		if h.Key == idHeader {
			return string(h.Value)
		}
	}
	return r.Topic + "/" + strconv.Itoa(int(r.Partition)) + "/" + strconv.FormatInt(r.Offset, 10)
}

// byKeyOrID chooses the partition by the key, as all clients of Kafka do, and by the ID if there is no key. The client would send
// messages without a key to the same partition for a long time, and one process would have all the work.
type byKeyOrID struct{ kgo.Partitioner }

func (b byKeyOrID) ForTopic(topic string) kgo.TopicPartitioner {
	return topicByKeyOrID{b.Partitioner.ForTopic(topic)}
}

type topicByKeyOrID struct{ kgo.TopicPartitioner }

func (t topicByKeyOrID) RequiresConsistency(*kgo.Record) bool { return true }

func (t topicByKeyOrID) Partition(r *kgo.Record, n int) int {
	if r.Key == nil {
		r = &kgo.Record{Key: []byte(idOf(r))}
	}
	return t.TopicPartitioner.Partition(r, n)
}

func (q *Queue) String() string { return fmt.Sprintf("topic %s, group %s", q.topic, q.group) }
