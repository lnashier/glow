//go:build darwin || linux || windows

package queueserver

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
)

// keyedLease is longer than the lease of the other tests. A worker that can't extend a lease in time, because the machine is
// busy, would lose its key while it still works.
const keyedLease = 3 * time.Second

func keyOf(n int) string { return fmt.Sprintf("key%d", n%7) }

// runKeyedWorker stores batches of numbers. It asks the guard before and after each one.
func runKeyedWorker(addr, guard, id string) error {
	in, middle := NewClient("http://"+addr+"/in", keyedLease), NewClient("http://"+addr+"/middle", keyedLease)
	ask := func(what string, b pipe.KeyBatch[string, int]) error {
		resp, err := http.PostForm(guard+"/"+what, url.Values{"worker": {id}, "key": {b.Key}, "items": {strings.Trim(fmt.Sprint(b.Items), "[]")}})
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	p := pipe.New(glow.StopGracetime(time.Second))
	numbers, bad := pipe.Decode(pipe.Consume(p, in, pipe.MaxInFlight(100)), pipe.JSON[int]())
	bad.Redeliver(nil)
	saved, bad := pipe.Through(numbers, middle, pipe.JSON[int](), pipe.MaxInFlight(100), pipe.PartitionBy(keyOf))
	bad.Redeliver(nil)
	pipe.BatchBy(saved, keyOf, 10, 10*time.Millisecond).Capture(func(_ context.Context, b pipe.KeyBatch[string, int]) error {
		if err := ask("enter", b); err != nil {
			return err
		}
		time.Sleep(time.Duration(rand.IntN(5000)) * time.Microsecond)
		return ask("leave", b)
	}, pipe.Replicas(4))
	return p.Run(context.Background())
}

// guard knows which worker works on which key.
type guard struct {
	mu        sync.Mutex
	dead      map[string]bool
	working   map[string]map[string]int // batches by key and worker
	stored    map[string]int
	last      map[string]string
	moves     int
	conflicts []string
}

func (g *guard) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	worker, key := r.FormValue("worker"), r.FormValue("key")
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dead[worker] {
		return // the request was still on its way
	}
	if g.working[key] == nil {
		g.working[key] = make(map[string]int)
	}
	if r.URL.Path == "/enter" {
		g.working[key][worker]++
		if len(g.working[key]) > 1 {
			g.conflicts = append(g.conflicts, fmt.Sprintf("%s: %v", key, g.working[key]))
		}
		if g.last[key] != "" && g.last[key] != worker {
			g.moves++
		}
		g.last[key] = worker
		return
	}
	if g.working[key][worker]--; g.working[key][worker] == 0 {
		delete(g.working[key], worker)
	}
	for _, n := range strings.Fields(r.FormValue("items")) {
		g.stored[n]++
	}
}

func (g *guard) kill(worker string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.dead[worker] = true
	for _, workers := range g.working {
		delete(workers, worker)
	}
}

func (g *guard) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.stored)
}

// TestKillKeyed kills workers, and starts others. No key may be in two of them, and no item may be lost.
func TestKillKeyed(t *testing.T) {
	mux := http.NewServeMux()
	for _, name := range []string{"in", "middle"} {
		s := New(memqueue.New(), keyedLease)
		defer s.Close()
		mux.Handle("/"+name+"/", http.StripPrefix("/"+name, s))
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr).String()

	g := &guard{dead: map[string]bool{}, working: map[string]map[string]int{}, stored: map[string]int{}, last: map[string]string{}}
	guardServer := httptest.NewServer(g)
	defer guardServer.Close()

	type worker struct {
		*process
		id string
	}
	started := 0
	start := func() worker {
		started++
		id := fmt.Sprintf("worker%d", started)
		return worker{startProcess(t, "keyed", addr, "", childGuard+"="+guardServer.URL, childID+"="+id), id}
	}
	workers := []worker{start(), start(), start()}
	defer func() {
		for _, w := range workers {
			w.kill()
			if out := w.out.String(); out != "" {
				t.Errorf("%s says %q", w.id, out)
			}
		}
	}()

	client := NewClient("http://"+addr+"/in", keyedLease)
	published := 0
	for i := range *kills {
		for end := time.Now().Add(time.Duration(50+rand.IntN(100)) * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			var group []pipe.Message
			for range 10 {
				group = append(group, pipe.Message{ID: fmt.Sprintf("m%d", published), Body: fmt.Append(nil, published)})
				published++
			}
			if err := client.Publish(context.Background(), group...); err != nil {
				t.Fatal(err)
			}
		}
		if i%3 == 2 { // let the keys move without a crash too
			workers = append(workers, start())
		}
		k := rand.IntN(len(workers))
		workers[k].kill()
		g.kill(workers[k].id)
		if len(workers) > 4 {
			workers = append(workers[:k], workers[k+1:]...)
		} else {
			workers[k] = start()
		}
	}
	for deadline := time.Now().Add(60 * time.Second); g.count() < published; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d items are lost", published-g.count(), published)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.conflicts {
		t.Errorf("a key was in two processes: %s", c)
	}
	t.Logf("%d items stored, keys have moved %d times between %d processes", published, g.moves, started)
}
