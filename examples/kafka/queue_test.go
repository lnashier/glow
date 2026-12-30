package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/queuetest"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// The tests use a fake server in the same process. With KAFKA_BROKERS, they use a real one, see README.md. It must accept a session of 2
// seconds, as the one in compose.yaml does.

// startServer returns the addresses of a server. The fake one is nil if it is a real one.
func startServer(t testing.TB) ([]string, *kfake.Cluster) {
	t.Helper()
	if brokers, err := brokersOf(); err == nil {
		return brokers, nil
	}
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.GroupMinSessionTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c.ListenAddrs(), c
}

const testSession = 2 * time.Second

// newTopic creates an empty topic, and returns a function that connects to it as another process.
func newTopic(t testing.TB, brokers []string, partitions int32) (string, func(...kgo.Opt) *Queue) {
	t.Helper()
	topic, err := createTopic(t.Context(), brokers, "glow-test-", partitions)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := deleteTopic(brokers, topic); err != nil {
			t.Error(err)
		}
	})
	return topic, func(opt ...kgo.Opt) *Queue {
		q, err := NewQueue(brokers, topic, topic, testSession, opt...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(q.Close)
		return q
	}
}

func TestQueue(t *testing.T) {
	t.Parallel()
	queuetest.Run(t, func(t *testing.T) pipe.Queue {
		brokers, _ := startServer(t)
		_, connect := newTopic(t, brokers, 3)
		return connect()
	})
}

func TestKeys(t *testing.T) {
	t.Parallel()
	queuetest.RunKeyed(t, func(t *testing.T) func() pipe.KeyedQueue {
		brokers, _ := startServer(t)
		_, connect := newTopic(t, brokers, 6)
		return func() pipe.KeyedQueue { return connect() }
	})
}

type delivery = pipe.Delivery[pipe.Message]

// get accepts up to n messages.
func get(t *testing.T, q *Queue, n int, d time.Duration) (all []delivery) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	if err := q.Receive(ctx, func(d delivery) bool {
		if len(all) == n || ctx.Err() != nil {
			return false
		}
		if all = append(all, d); len(all) == n {
			cancel()
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	return all
}

func messages(n int) []pipe.Message {
	all := make([]pipe.Message, n)
	for i := range all {
		all[i] = pipe.Message{ID: fmt.Sprintf("m%d", i), Key: fmt.Sprintf("k%d", i%40), Body: fmt.Append(nil, i)}
	}
	return all
}

func mustPublish(t testing.TB, q *Queue, all ...pipe.Message) {
	t.Helper()
	if err := q.Publish(t.Context(), all...); err != nil {
		t.Fatal(err)
	}
}

func TestSession(t *testing.T) {
	if _, err := NewQueue([]string{"localhost:1"}, "t", "g", time.Millisecond); !errors.Is(err, errSession) {
		t.Errorf("got %v", err)
	}
	q, err := NewQueue([]string{"localhost:1"}, "t", "g", 0)
	if err != nil || q.session != defaultSession {
		t.Fatalf("got %v", err)
	}
	q.Close()
}

// One message is too large. The others are stored.
func TestTooLarge(t *testing.T) {
	t.Parallel()
	brokers, _ := startServer(t)
	_, connect := newTopic(t, brokers, 3)
	q := connect()
	all := messages(5)
	all[2].Body = make([]byte, 3<<20)
	err := q.Publish(t.Context(), all...)
	e, ok := errors.AsType[*pipe.PublishError](err)
	if !ok || len(e.Errs) != len(all) {
		t.Fatalf("got %v", err)
	}
	for i, err := range e.Errs {
		if errors.Is(err, kerr.MessageTooLarge) != (i == 2) || i == 2 && fmt.Sprintf("%T", err) != fmt.Sprintf("%T", pipe.Permanent(errTaken)) {
			t.Errorf("%d: got %v", i, err)
		}
	}
	if got := get(t, q, 5, 3*time.Second); len(got) != 4 {
		t.Errorf("%d messages are stored", len(got))
	}
}

// Other programs know nothing about the header with the ID, and we use the same partitions as they do for a key.
func TestForeignMessages(t *testing.T) {
	t.Parallel()
	brokers, _ := startServer(t)
	topic, connect := newTopic(t, brokers, 5)
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.DefaultProduceTopic(topic))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	r, err := client.ProduceSync(t.Context(), &kgo.Record{Key: []byte("k7"), Value: []byte("x"), Headers: []kgo.RecordHeader{{Key: "a", Value: []byte("1")}}}).First()
	if err != nil {
		t.Fatal(err)
	}
	q := connect()
	got := get(t, q, 1, 10*time.Second)
	if want := fmt.Sprintf("%s/%d/0", topic, r.Partition); len(got) != 1 || got[0].ID != want || got[0].Item.Key != "k7" || got[0].Item.Headers["a"] != "1" || string(got[0].Item.Body) != "x" {
		t.Fatalf("got %+v, want the ID %s", got, want)
	}
	if n := q.producer; n == nil {
		t.Fatal()
	}
	ours := pack(pipe.Message{Key: "k7"})
	if p := (byKeyOrID{kgo.StickyKeyPartitioner(nil)}).ForTopic(topic).Partition(ours, 5); p != int(r.Partition) {
		t.Errorf("the key is in partition %d and %d", r.Partition, p)
	}
	_ = got[0].Ack(t.Context())
}

// Messages without a key are spread, even if they are published one by one.
func TestSpread(t *testing.T) {
	counts := make([]int, 6)
	p := (byKeyOrID{kgo.StickyKeyPartitioner(nil)}).ForTopic("t")
	for i := range 600 {
		counts[p.Partition(pack(pipe.Message{ID: fmt.Sprint(i)}), len(counts))]++
	}
	if slices.Min(counts) < 50 {
		t.Errorf("got %v", counts)
	}
}

// Trying again doesn't help if there is no such topic, or it is not allowed to read it.
func TestReceiveFails(t *testing.T) {
	t.Parallel()
	brokers, fake := startServer(t)
	q, err := NewQueue(brokers, "glow-test-missing", "glow-test-missing", testSession)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	begin := time.Now()
	if err := q.Receive(t.Context(), func(delivery) bool { return true }); !errors.Is(err, kerr.UnknownTopicOrPartition) || time.Since(begin) > 2*mostMissing {
		t.Errorf("got %v after %v", err, time.Since(begin))
	}
	if q.member != nil {
		t.Error("it is still a member")
	}

	if fake == nil {
		return
	}
	_, connect := newTopic(t, brokers, 1)
	fake.ControlKey(int16(kmsg.JoinGroup), func(r kmsg.Request) (kmsg.Response, error, bool) {
		fake.KeepControl()
		resp := r.ResponseKind().(*kmsg.JoinGroupResponse)
		resp.ErrorCode = kerr.GroupAuthorizationFailed.Code
		return resp, nil, true
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := connect().Receive(ctx, func(delivery) bool { return true }); !errors.Is(err, kerr.GroupAuthorizationFailed) {
		t.Errorf("got %v", err)
	}
}

// Without a server, Receive waits, and stops when it is told to.
func TestNoServer(t *testing.T) {
	t.Parallel()
	q, err := NewQueue([]string{"127.0.0.1:1"}, "t", "g", testSession)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	begin := time.Now()
	if err := q.Receive(ctx, func(delivery) bool { return true }); err != nil || time.Since(begin) > 9*time.Second {
		t.Errorf("got %v after %v", err, time.Since(begin))
	}
}

// Everything is given back with a delay, as if a database was down. Only a part of the messages waits in memory.
func TestAllWait(t *testing.T) {
	t.Parallel()
	brokers, _ := startServer(t)
	_, connect := newTopic(t, brokers, 1)
	q := connect()
	mustPublish(t, q, messages(8000)...)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	n := 0
	if err := q.Receive(ctx, func(d delivery) bool {
		n++
		return d.Release(ctx, pipe.Redelivery{After: time.Hour}) == nil
	}); err != nil {
		t.Fatal(err)
	}
	if n < mostOpen || n > mostOpen+2*mostRecords {
		t.Errorf("%d messages were waiting", n)
	}
	// They come again at once with the next member, and all the others too
	seen := map[string]bool{}
	ctx, cancel = context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_ = connect().Receive(ctx, func(d delivery) bool {
		if d.Attempt != 1 && d.Attempt != 2 {
			t.Errorf("%s: attempt %d", d.ID, d.Attempt)
		}
		seen[d.ID] = true
		if len(seen) == 8000 {
			cancel()
		}
		return d.Ack(ctx) == nil
	})
	if len(seen) != 8000 {
		t.Errorf("got %d messages", len(seen))
	}
}

// One message never ends. The others go on until it holds back the position too far, and none of them is done again.
func TestStuck(t *testing.T) {
	t.Parallel()
	brokers, _ := startServer(t)
	_, connect := newTopic(t, brokers, 1)
	q := connect()
	mustPublish(t, q, messages(8000)...)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var stuck *delivery
	n := 0
	if err := q.Receive(ctx, func(d delivery) bool {
		if stuck == nil {
			stuck = &d
			return true
		}
		n++
		return d.Ack(ctx) == nil
	}); err != nil {
		t.Fatal(err)
	}
	if n < mostAhead || n > mostAhead+2*mostRecords {
		t.Errorf("%d messages are done", n)
	}
	_ = stuck.Release(t.Context(), pipe.Redelivery{})
	if got := get(t, connect(), 8000, 5*time.Second); len(got) > 0 && got[0].ID != stuck.ID || len(got) < 1 {
		t.Errorf("got %d messages", len(got))
	} else {
		for _, d := range got {
			_ = d.Release(t.Context(), pipe.Redelivery{})
		}
	}
}

// partitionsOf returns which partitions belong to the process.
func partitionsOf(q *Queue) (all []int32) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.member == nil {
		return nil
	}
	q.member.mu.Lock()
	defer q.member.mu.Unlock()
	for id, p := range q.member.owned {
		if !p.moving {
			all = append(all, id)
		}
	}
	return all
}

func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !f(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited in vain until %s", what)
		}
	}
}

// Kafka asks for partitions back while messages are in progress. They are told to stop after a while. The first process doesn't listen
// for longer than the session, and everybody has to wait for it. Messages of partitions that stay are not told to stop, no matter
// how long that takes.
func TestMove(t *testing.T) {
	t.Parallel()
	brokers, _ := startServer(t)
	topic, connect := newTopic(t, brokers, 6)
	a, b, c := connect(), connect(), connect()
	a.drain, b.drain = 500*time.Millisecond, 500*time.Millisecond
	partitioner := (byKeyOrID{kgo.StickyKeyPartitioner(nil)}).ForTopic(topic)

	var mu sync.Mutex
	where := map[string]int{} // process that works on the key
	busy := map[string]int{}
	done := map[string]int{}
	told := 0
	started := 0
	stop := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls sync.WaitGroup
	run := func(id int, q *Queue, ignores time.Duration) {
		work := func(d delivery) bool {
			select {
			case <-stop:
				return true
			case <-d.Context.Done():
			}
			partition := int32(partitioner.Partition(&kgo.Record{Key: []byte(d.Item.Key)}, 6))
			if slices.Contains(partitionsOf(q), partition) {
				t.Errorf("%s was told to stop in process %d, but its partition stays there", d.ID, id)
			}
			mu.Lock()
			told++
			mu.Unlock()
			time.Sleep(ignores)
			return false
		}
		calls.Go(func() {
			if err := q.Receive(ctx, func(d delivery) bool {
				key := d.Item.Key
				mu.Lock()
				defer mu.Unlock()
				started++
				if busy[key] > 0 && where[key] != id {
					t.Errorf("key %s is in the processes %d and %d", key, where[key], id)
				}
				where[key] = id
				busy[key]++
				calls.Go(func() {
					ok := work(d)
					mu.Lock()
					busy[key]--
					if ok {
						done[d.ID]++
					}
					mu.Unlock()
					if ok {
						_ = d.Ack(context.Background())
					} else {
						_ = d.Release(context.Background(), pipe.Redelivery{Uncounted: true})
					}
				})
				return true
			}); err != nil {
				t.Error(err)
			}
		})
	}
	run(1, a, 3*testSession)
	run(2, b, 0)
	until(t, "both have three partitions", func() bool { return len(partitionsOf(a)) == 3 && len(partitionsOf(b)) == 3 })
	mustPublish(t, a, messages(200)...)
	until(t, "all messages are in progress", func() bool { mu.Lock(); defer mu.Unlock(); return started == 200 })
	begin := time.Now()
	run(3, c, 0)
	until(t, "the third one has two partitions", func() bool { return len(partitionsOf(c)) == 2 })
	if took := time.Since(begin); took < 3*testSession {
		t.Errorf("it has got them after %v, while the first process was still working on them", took)
	}
	until(t, "the messages are in progress again", func() bool { mu.Lock(); defer mu.Unlock(); return started == 200+told })
	close(stop)
	until(t, "all messages are done", func() bool { mu.Lock(); defer mu.Unlock(); return len(done) == 200 })
	cancel()
	calls.Wait()
	if told == 0 {
		t.Error("nothing was told to stop")
	}
	for id, n := range done {
		if n != 1 {
			t.Errorf("%s was done %d times", id, n)
		}
	}
}

// Kafka refuses to store positions for a while. What was done meanwhile is stored later.
func TestStoreFails(t *testing.T) {
	t.Parallel()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.GroupMinSessionTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	_, connect := newTopic(t, c.ListenAddrs(), 1)
	var fails atomic.Bool
	c.ControlKey(int16(kmsg.OffsetCommit), func(r kmsg.Request) (kmsg.Response, error, bool) {
		c.KeepControl()
		if !fails.Load() {
			return nil, nil, false
		}
		req := r.(*kmsg.OffsetCommitRequest)
		resp := req.ResponseKind().(*kmsg.OffsetCommitResponse)
		for _, t := range req.Topics {
			rt := kmsg.NewOffsetCommitResponseTopic()
			rt.Topic, rt.TopicID = t.Topic, t.TopicID
			for _, p := range t.Partitions {
				rp := kmsg.NewOffsetCommitResponseTopicPartition()
				rp.Partition, rp.ErrorCode = p.Partition, kerr.InvalidCommitOffsetSize.Code
				rt.Partitions = append(rt.Partitions, rp)
			}
			resp.Topics = append(resp.Topics, rt)
		}
		return resp, nil, true
	})
	q := connect()
	mustPublish(t, q, messages(20)...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := 0
	if err := q.Receive(ctx, func(d delivery) bool {
		fails.Store(true)
		if n++; n == 20 {
			time.AfterFunc(5*storeEvery, func() { fails.Store(false); cancel() })
		}
		return d.Ack(ctx) == nil
	}); err != nil {
		t.Fatal(err)
	}
	if again := get(t, connect(), 1, time.Second); len(again) > 0 {
		t.Errorf("%s came again, although it was done", again[0].ID)
	}
}

// A message may crash the process as soon as it is in the pipeline. So its delivery must be stored by then.
func TestCountsFirst(t *testing.T) {
	t.Parallel()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.GroupMinSessionTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	_, connect := newTopic(t, c.ListenAddrs(), 1)
	q := connect()
	mustPublish(t, q, messages(20)...)
	var stored atomic.Bool
	c.ControlKey(int16(kmsg.OffsetCommit), func(kmsg.Request) (kmsg.Response, error, bool) {
		c.KeepControl()
		c.SleepControl(func() { time.Sleep(300 * time.Millisecond) })
		stored.Store(true)
		return nil, nil, false
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	n := 0
	_ = q.Receive(ctx, func(d delivery) bool {
		if !stored.Load() {
			t.Errorf("%s is in the pipeline, but its delivery is not stored", d.ID)
		}
		if n++; n == 20 {
			cancel()
		}
		return d.Ack(ctx) == nil
	})
	if n != 20 {
		t.Errorf("got %d messages", n)
	}
}

// A partition was taken away and came back, and the pipeline is still working on a message from before. The new delivery of the message
// must not be touched.
func TestSettleLate(t *testing.T) {
	old, again := newPartition(3), newPartition(3)
	m := &member{receivers: 1, owned: map[int32]*owned{3: {partition: old}}, changed: make(chan struct{})}
	late := old.receive(&kgo.Record{Offset: 7})
	old.handOut(late)
	m.owned[3] = &owned{partition: again}
	again.receive(&kgo.Record{Offset: 7})
	for _, back := range []*pipe.Redelivery{nil, {}} {
		if err := m.settle(late, back); !errors.Is(err, errTaken) {
			t.Errorf("got %v", err)
		}
	}
	if again.open[7] == nil || again.out != 0 {
		t.Error("the new delivery has changed")
	}
}

func TestBrokers(t *testing.T) {
	t.Setenv("KAFKA_BROKERS", "")
	if _, err := brokersOf(); !errors.Is(err, errNoBrokers) {
		t.Errorf("got %v", err)
	}
	t.Setenv("KAFKA_BROKERS", "a:1,b:2")
	if got, err := brokersOf(); err != nil || !slices.Equal(got, []string{"a:1", "b:2"}) {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("GLOW_TEST_WORKER") != "" {
		workerMain()
		return
	}
	os.Exit(m.Run())
}
