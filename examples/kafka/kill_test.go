package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/twmb/franz-go/pkg/kgo"
)

// These tests run several processes. Each one is this test program again, with workerMain instead of the tests.

// workerMain works on the messages of a topic, and prints what it does.
func workerMain() {
	flags := flag.NewFlagSet("worker", flag.ExitOnError)
	brokers := flags.String("brokers", "", "")
	topic := flags.String("topic", "", "")
	work := flags.Duration("work", time.Millisecond, "time for each message")
	poison := flags.String("poison", "", "ID of a message that crashes the process")
	_ = flags.Parse(os.Args[1:])
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()

	// This process is cut off from Kafka for as long as the input tells it. Packets just disappear then
	var cut atomic.Bool
	go func() {
		for lines := bufio.NewScanner(os.Stdin); lines.Scan(); {
			cut.Store(lines.Text() == "cut")
		}
		os.Exit(1) // the test is gone
	}()
	q, err := NewQueue(strings.Split(*brokers, ","), *topic, *topic, testSession, kgo.Dialer(func(ctx context.Context, network, address string) (net.Conn, error) {
		if cut.Load() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		c, err := new(net.Dialer).DialContext(ctx, network, address)
		return &badConn{Conn: c, cut: &cut}, err
	}))
	if err != nil {
		panic(err)
	}
	defer q.Close()

	p := pipe.New(glow.StopOnDone(), glow.StopGracetime(5*time.Second))
	fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, q, pipe.MaxInFlight(100)), 3)
	exhausted.Capture(func(_ context.Context, f pipe.Failed[pipe.Message]) error {
		fmt.Println("aside", f.Item.ID, f.Item.Key)
		return nil
	})
	pipe.TryCapture(fresh, func(ctx context.Context, m pipe.Message) error {
		fmt.Println("begin", m.ID, m.Key)
		if m.ID == *poison {
			time.Sleep(20 * time.Millisecond)
			os.Exit(1)
		}
		select {
		case <-time.After(*work):
		case <-ctx.Done():
			fmt.Println("end", m.ID, m.Key)
			return errors.New("told to stop")
		}
		fmt.Println("done", m.ID, m.Key)
		return nil
	}, pipe.Replicas(8)).Redeliver(nil)
	if err := p.Run(ctx); err != nil {
		fmt.Println("failed", "-", "-", err)
	}
}

// badConn is a connection that is dead for as long as cut is set. What is written meanwhile disappears, so it is broken after that, as
// when a firewall has forgotten it.
type badConn struct {
	net.Conn
	cut    *atomic.Bool
	broken atomic.Bool
}

var errBroken = errors.New("connection reset")

func (c *badConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	for c.cut.Load() {
		c.broken.Store(true)
		time.Sleep(10 * time.Millisecond)
	}
	if c.broken.Load() {
		return 0, errBroken
	}
	return n, err
}

func (c *badConn) Write(b []byte) (int, error) {
	if c.cut.Load() {
		c.broken.Store(true)
		return len(b), nil
	}
	if c.broken.Load() {
		_ = c.Conn.Close() // wakes up Read
		return 0, errBroken
	}
	return c.Conn.Write(b)
}

// workers watches what the processes print.
type workers struct {
	t       *testing.T
	args    []string
	reading sync.WaitGroup

	mu      sync.Mutex
	done    map[string]int
	aside   map[string]bool
	working map[string]map[string]int // process by message, for each key
}

func newWorkers(t *testing.T, messages int) *workers {
	t.Helper()
	brokers, _ := startServer(t)
	topic, connect := newTopic(t, brokers, 6)
	all := make([]pipe.Message, messages)
	for i := range all {
		all[i] = pipe.Message{ID: fmt.Sprintf("m%d", i), Key: fmt.Sprintf("k%d", i%40)}
	}
	mustPublish(t, connect(), all...)
	w := &workers{t: t, args: []string{"-brokers", strings.Join(brokers, ","), "-topic", topic}, done: map[string]int{}, aside: map[string]bool{}, working: map[string]map[string]int{}}
	return w
}

type process struct {
	*exec.Cmd
	input  interface{ Write([]byte) (int, error) }
	exited chan struct{}
}

func (w *workers) start(args ...string) *process {
	w.t.Helper()
	c := exec.Command(os.Args[0], append(args, w.args...)...)
	c.Env = append(os.Environ(), "GLOW_TEST_WORKER=1")
	c.Stderr = nil // the log
	in, err := c.StdinPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := c.StdoutPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		w.t.Fatal(err)
	}
	exited := make(chan struct{})
	id := c.Process.Pid
	w.reading.Go(func() {
		defer close(exited)
		for lines := bufio.NewScanner(out); lines.Scan(); {
			f := strings.Fields(lines.Text())
			w.mu.Lock()
			what, message, key := f[0], f[1], f[2]
			if w.working[key] == nil {
				w.working[key] = map[string]int{}
			}
			switch what {
			case "begin":
				for other, p := range w.working[key] {
					if p != id {
						w.t.Errorf("%s with the key %s is in process %d, while %s is in process %d", message, key, id, other, p)
					}
				}
				w.working[key][message] = id
			case "done":
				w.done[message]++
				delete(w.working[key], message)
			case "end":
				delete(w.working[key], message)
			case "aside":
				w.aside[message] = true
			default:
				w.t.Errorf("process %d: %s", id, lines.Text())
			}
			w.mu.Unlock()
		}
		_ = c.Wait()
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, all := range w.working {
			for message, p := range all {
				if p == id {
					delete(all, message)
				}
			}
		}
	})
	w.t.Cleanup(func() { _ = c.Process.Kill() })
	return &process{c, in, exited}
}

func (w *workers) stop(all ...*process) {
	for _, c := range all {
		_ = c.Process.Signal(syscall.SIGTERM)
	}
	for _, c := range all {
		<-c.exited
	}
}

func (w *workers) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.done) + len(w.aside)
}

func (w *workers) isAside(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.aside[id]
}

// wait returns when n messages are done.
func (w *workers) wait(n int, d time.Duration) {
	w.t.Helper()
	for end := time.Now().Add(d); w.count() < n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("only %d of %d messages are done", w.count(), n)
		}
	}
}

// repeated returns how many messages were done again.
func (w *workers) repeated() (n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, times := range w.done {
		n += times - 1
	}
	return n
}

// Processes come and go gracefully. Nothing is done twice.
func TestComeAndGo(t *testing.T) {
	t.Parallel()
	const messages = 12_000
	w := newWorkers(t, messages)
	all := []*process{w.start("-work", "10ms"), w.start("-work", "10ms"), w.start("-work", "10ms")}
	for i := 0; w.count() < messages*2/3 && i < 20; i++ {
		time.Sleep(700 * time.Millisecond)
		w.stop(all[i%3])
		all[i%3] = w.start("-work", "10ms")
	}
	w.wait(messages, 30*time.Second)
	w.stop(all...)
	if n := w.repeated(); n > 0 {
		t.Errorf("%d messages were done again", n)
	}
}

// Processes are killed. Others take over after the session, and only a few messages are done again.
func TestKill(t *testing.T) {
	t.Parallel()
	const messages, kills = 12_000, 4
	w := newWorkers(t, messages)
	all := []*process{w.start("-work", "3ms"), w.start("-work", "3ms"), w.start("-work", "3ms")}
	for i := range kills {
		w.wait((i+1)*messages/(kills+2), 30*time.Second)
		_ = all[i%3].Process.Kill()
		<-all[i%3].exited
		all[i%3] = w.start("-work", "3ms")
	}
	w.wait(messages, 60*time.Second)
	w.stop(all...)
	if n := w.repeated(); n > kills*1000 {
		t.Errorf("%d messages were done again", n)
	} else {
		t.Logf("%d messages were done again after %d kills", n, kills)
	}
}

// A message crashes each process that gets it, until it is set aside.
func TestPoison(t *testing.T) {
	t.Parallel()
	const messages = 600
	w := newWorkers(t, messages)
	starts := 0
	for w.count() < messages {
		if starts++; starts > 8 {
			t.Fatalf("only %d of %d messages are done, m300 was set aside is %t", w.count(), messages, w.isAside("m300"))
		}
		c := w.start("-poison", "m300")
		for w.count() < messages {
			select {
			case <-c.exited:
			case <-time.After(20 * time.Millisecond):
				continue
			}
			break
		}
		if w.count() == messages {
			w.stop(c)
		}
	}
	if !w.isAside("m300") {
		t.Error("the message was not set aside")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	t.Logf("%d starts, %d messages were set aside", starts, len(w.aside))
}

// A process is cut off for longer than the session, and doesn't know that others have its messages. No key may be in two processes, and
// the messages are longer than the session, so this process has to stop the work on them.
func TestCutOff(t *testing.T) {
	t.Parallel()
	const messages = 400
	w := newWorkers(t, messages)
	a, b := w.start("-work", "5s"), w.start("-work", "20ms")
	time.Sleep(testSession)
	_, _ = a.input.Write([]byte("cut\n"))
	time.Sleep(3 * testSession)
	_, _ = a.input.Write([]byte("back\n"))
	w.wait(messages, 60*time.Second)
	w.stop(a, b)
}
