package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lnashier/glow"
)

const ms = time.Millisecond

type nodeFunc = func(ctx context.Context, data any, emit func(any)) error

// build makes a network with a monitor. Links are written like "a b".
func build(t *testing.T, nodes map[string]nodeFunc, links []string, opt ...glow.NetworkOpt) (*Monitor, *glow.Network) {
	t.Helper()
	m := NewMonitor()
	n := glow.New(append([]glow.NetworkOpt{m.Option()}, opt...)...)
	for key, f := range nodes {
		if _, err := n.AddNode(glow.Key(key), glow.EmitFunc(f)); err != nil {
			t.Fatal(err)
		}
	}
	connect(t, n, links...)
	return m, n
}

func connect(t *testing.T, n *glow.Network, links ...string) {
	t.Helper()
	for _, l := range links {
		from, to, _ := strings.Cut(l, " ")
		if err := n.AddLink(from, to); err != nil {
			t.Fatal(err)
		}
	}
}

// feed emits items until it is stopped, with a pause after each one.
func feed(pause time.Duration) nodeFunc {
	return func(ctx context.Context, _ any, emit func(any)) error {
		for ctx.Err() == nil {
			emit(1)
			sleep(ctx, pause)
		}
		return nil
	}
}

func work(d time.Duration) nodeFunc {
	return func(ctx context.Context, data any, emit func(any)) error {
		sleep(ctx, d)
		emit(data)
		return nil
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// runFor stops the network slightly earlier, so that it is clear what happens before that.
func runFor(t *testing.T, n *glow.Network, d time.Duration) {
	t.Helper()
	time.AfterFunc(d-ms/2, func() { _ = n.Stop() })
	if err := n.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	synctest.Wait() // for the ends of the nodes
}

func nodeOf(t *testing.T, m *Monitor, key string) step {
	t.Helper()
	for _, s := range m.read("test", 0).Steps {
		if s.Key == key {
			return s
		}
	}
	t.Fatalf("no node %s", key)
	return step{}
}

func near(got, want float64) bool { return math.Abs(got-want) < 0.02 }

func check(t *testing.T, s step, idle, busy, blocked float64) {
	t.Helper()
	if !near(s.Idle, idle) || !near(s.Busy, busy) || !near(s.Blocked, blocked) {
		t.Errorf("%s: idle %.2f, busy %.2f, blocked %.2f, want %.2f, %.2f, %.2f", s.Key, s.Idle, s.Busy, s.Blocked, idle, busy, blocked)
	}
}

// The slow worker of two that share the data is found, and the fast one is not blamed.
func TestMonitorTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"slow": work(20 * ms), "half": work(5 * ms), "end": work(0)}, nil)
		if _, err := n.AddNode(glow.Key("feed"), glow.EmitFunc(feed(10*ms)), glow.Distributor()); err != nil {
			t.Fatal(err)
		}
		connect(t, n, "feed half", "half slow", "slow end", "feed end")
		runFor(t, n, time.Second)
		if s := nodeOf(t, m, "slow"); s.Busy < 0.9 || s.Replicas != 1 {
			t.Errorf("got %+v", s)
		}
		s := nodeOf(t, m, "half")
		if s.Busy > 0.5 || !near(s.Idle+s.Busy+s.Blocked, 1) {
			t.Errorf("got %+v", s)
		}
		if f := nodeOf(t, m, "feed"); !f.Distributor || f.In != 0 || f.Out < 90 {
			t.Errorf("got %+v", f)
		}
	})
}

// A node handles one item at a time for each link. When one link is at its limit, the average doesn't show it.
func TestMonitorLinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"heavy": feed(0), "light1": feed(500 * ms), "light2": feed(500 * ms), "join": work(10 * ms)},
			[]string{"heavy join", "light1 join", "light2 join"})
		runFor(t, n, time.Second)
		s := nodeOf(t, m, "join")
		check(t, s, 1.96, 1.04, 0)
		if len(s.Lanes) != 3 || s.Replicas != 3 {
			t.Fatalf("got %+v", s)
		}
		if l := s.Lanes[0]; l.From != "heavy" || !near(l.Busy, 1) || l.In < 95 {
			t.Errorf("got %+v", l)
		}
		if l := s.Lanes[1]; l.From != "light1" || !near(l.Busy, 0.02) || !near(l.Idle, 0.98) || l.In != 2 {
			t.Errorf("got %+v", l)
		}
	})
}

// Eight goroutines of one call wait at the same time. That is one blocked call.
func TestMonitorConcurrentEmits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"feed": feed(0), "end": work(10 * ms), "many": func(_ context.Context, data any, emit func(any)) error {
			time.Sleep(20 * ms)
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() { emit(data) })
			}
			wg.Wait()
			return nil
		}}, []string{"feed many", "many end"})
		runFor(t, n, time.Second)
		s := nodeOf(t, m, "many")
		if !near(s.Idle+s.Busy+s.Blocked, 1) || s.Blocked < 0.6 || s.Blocked > 0.85 {
			t.Errorf("got %+v", s)
		}
	})
}

// What a goroutine emits after the function has returned is not a part of any call.
func TestMonitorLateEmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"feed": feed(100 * ms), "end": work(0), "late": func(_ context.Context, data any, emit func(any)) error {
			go func() {
				time.Sleep(10 * ms)
				emit(data)
			}()
			return nil
		}}, []string{"feed late", "late end"})
		runFor(t, n, time.Second)
		s := nodeOf(t, m, "late")
		check(t, s, 1, 0, 0)
		if s.In != 10 || s.Out != 0 {
			t.Errorf("got %+v", s)
		}
	})
}

// All sessions are added up, also for a node that gets nothing to do. Time between them doesn't count.
func TestMonitorSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"feed": feed(100 * ms), "half": work(50 * ms), "end": work(0), "unused": work(0),
			"drop": func(context.Context, any, func(any)) error { return nil }},
			[]string{"feed half", "half end", "feed drop", "drop unused"})
		for i := range 4 {
			total := float64(i + 1)
			runFor(t, n, time.Second)
			check(t, nodeOf(t, m, "half"), total/2, total/2, 0)
			check(t, nodeOf(t, m, "end"), total, 0, 0)
			check(t, nodeOf(t, m, "unused"), total, 0, 0)
			check(t, nodeOf(t, m, "feed"), 0, total, 0)
			time.Sleep(time.Hour)
			check(t, nodeOf(t, m, "unused"), total, 0, 0)
			if s := nodeOf(t, m, "end"); s.State != "done" {
				t.Errorf("got %+v", s)
			}
		}
	})
}

// No number goes down when links are paused, removed and added between sessions.
func TestMonitorChangedLinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"a": feed(10 * ms), "b": feed(10 * ms), "join": work(ms), "end": work(0)},
			[]string{"a join", "b join", "join end"})
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		var last step
		var items int
		session := func(what string, lanes int) {
			t.Helper()
			runFor(t, n, time.Second)
			s := nodeOf(t, m, "join")
			if s.In < last.In || s.Out < last.Out || s.Idle < last.Idle || s.Busy < last.Busy || s.Replicas != lanes {
				t.Errorf("%s: %+v after %+v", what, s, last)
			}
			if got, want := s.Idle+s.Busy+s.Blocked-last.Idle-last.Busy-last.Blocked, float64(lanes); !near(got, want) {
				t.Errorf("%s: total has grown by %.2f, want %.2f", what, got, want)
			}
			last = s
			for _, e := range m.read("", 0).Edges {
				if e.From == "a" && e.To == "join" {
					if e.Items < items {
						t.Errorf("%s: link has %d items after %d", what, e.Items, items)
					}
					items = e.Items
				}
			}
		}
		session("both", 2)
		must(n.PauseLink("b", "join"))
		must(n.AddLink("b", "end"))
		session("one paused", 1)
		if s := nodeOf(t, m, "b"); s.State != "done" {
			t.Errorf("got %+v", s)
		}
		must(n.PauseLink("b", "end"))
		if s := nodeOf(t, m, "b"); s.State != "unused" {
			t.Errorf("all links are paused: %+v", s)
		}
		must(n.ResumeLink("b", "end"))
		must(n.ResumeLink("b", "join"))
		session("resumed", 2)
		must(n.RemoveLink("a", "join"))
		must(n.AddLink("a", "end"))
		session("one removed", 1)
		must(n.RemoveLink("a", "end"))
		must(n.AddLink("a", "join"))
		session("added again", 2)
	})
}

func TestMonitorStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"feed": feed(10 * ms), "end": work(0)}, nil)
		if _, err := n.AddNode(glow.Key("pairs"), glow.StreamFunc(func(_ context.Context, in <-chan any, emit func(any)) error {
			i := 0
			for data := range in {
				if i++; i%2 == 0 {
					emit(data)
				}
			}
			return nil
		})); err != nil {
			t.Fatal(err)
		}
		connect(t, n, "feed pairs", "pairs end")
		runFor(t, n, time.Second)
		s := nodeOf(t, m, "pairs")
		check(t, s, 0, 0, 0) // nobody knows when it works
		if !s.Stream || s.In < 98 || s.Out != s.In/2 {
			t.Errorf("got %+v", s)
		}
	})
}

func TestMonitorStates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		m, n := build(t, map[string]nodeFunc{"feed": feed(100 * ms), "stays": work(0), "short": func(_ context.Context, _ any, emit func(any)) error {
			emit(1)
			return nil
		}, "quits": func(context.Context, any, func(any)) error {
			if calls++; calls == 3 {
				return glow.ErrNodeGoingAway
			}
			return nil
		}}, []string{"feed quits", "feed stays", "short stays"})
		time.AfterFunc(500*ms, func() {
			for key, want := range map[string]string{"quits": "left", "stays": "", "feed": "", "short": "done"} {
				if s := nodeOf(t, m, key); s.State != want {
					t.Errorf("%s: state %q, want %q", key, s.State, want)
				}
			}
			check(t, nodeOf(t, m, "quits"), 0.2, 0, 0)
		})
		runFor(t, n, time.Second)
	})
}

// The page tells which node has failed, but not the error, because that could contain an item.
func TestMonitorFailure(t *testing.T) {
	m, n := build(t, map[string]nodeFunc{"feed": func(_ context.Context, _ any, emit func(any)) error {
		emit("card 4111")
		return nil
	}, "charge": func(_ context.Context, data any, _ func(any)) error { return fmt.Errorf("can't charge %v", data) }}, []string{"feed charge"})
	if err := n.Start(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if s := nodeOf(t, m, "charge"); s.State != "failed" {
		t.Errorf("got %+v", s)
	}
	w := httptest.NewRecorder()
	m.Handler("payments").ServeHTTP(w, httptest.NewRequest("GET", "/stats", nil))
	body := w.Body.String()
	if !strings.Contains(body, `"failure":{"node":"charge"`) || strings.Contains(body, "4111") {
		t.Error(body)
	}
}

// Errors that are caused only by stopping are not failures.
func TestMonitorStopIsNoFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, n := build(t, map[string]nodeFunc{"feed": func(ctx context.Context, _ any, _ func(any)) error {
			<-ctx.Done()
			return errors.New("interrupted")
		}, "end": work(0)}, []string{"feed end"})
		runFor(t, n, time.Second)
		if f := m.read("", 0).Failure; f != nil {
			t.Errorf("got %+v", f)
		}
	})
}

func TestMonitorProblems(t *testing.T) {
	m := NewMonitor()
	problem := func() string {
		w := httptest.NewRecorder()
		m.Handler("x").ServeHTTP(w, httptest.NewRequest("GET", "/stats", nil))
		var s stats
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s.Problem
	}
	if p := problem(); !strings.Contains(p, "No network") {
		t.Errorf("without a network: %q", p)
	}
	opt := m.Option()
	glow.New(opt)
	if p := problem(); p != "" {
		t.Errorf("with a network: %q", p)
	}
	glow.New(opt)
	if p := problem(); !strings.Contains(p, "more than one") {
		t.Errorf("with two networks: %q", p)
	}
}

// Numbers are read while a network with a cycle runs, stops and starts, for the race detector.
func TestMonitorConcurrent(t *testing.T) {
	m, n := build(t, map[string]nodeFunc{"a": feed(0), "b": work(0), "c": func(_ context.Context, data any, emit func(any)) error {
		if data == 1 {
			emit(2)
		}
		return nil
	}}, []string{"a b", "b c", "c b"})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			last := make(map[string]step)
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, s := range m.read("", 0).Steps {
					l := last[s.Key]
					if s.In < l.In || s.Out < l.Out || s.Idle < l.Idle || s.Busy < l.Busy || s.Blocked < l.Blocked {
						t.Errorf("%+v after %+v", s, l)
					}
					last[s.Key] = s
				}
			}
		})
	}
	for range 5 {
		time.AfterFunc(20*ms, func() { _ = n.Stop() })
		if err := n.Start(context.Background()); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
}
