//go:build darwin || linux || windows

package queueserver

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/diskqueue"
)

var kills = flag.Int("kills", 30, "how many processes each test kills")

// The test runs itself as other processes.
const (
	childMode  = "QUEUESERVER_TEST_CHILD"
	childAddr  = "QUEUESERVER_TEST_ADDR"
	childDir   = "QUEUESERVER_TEST_DIR"
	childGuard = "QUEUESERVER_TEST_GUARD"
	childID    = "QUEUESERVER_TEST_ID"

	testLease = time.Second
)

func TestMain(m *testing.M) {
	var err error
	switch os.Getenv(childMode) {
	case "":
		os.Exit(m.Run())
	case "server":
		err = runServer(os.Getenv(childAddr), os.Getenv(childDir))
	case "worker":
		err = runWorker(os.Getenv(childAddr))
	case "keyed":
		err = runKeyedWorker(os.Getenv(childAddr), os.Getenv(childGuard), os.Getenv(childID))
	case "caller":
		if err = runCaller(os.Getenv(childAddr)); err == nil {
			os.Exit(0)
		}
	}
	fmt.Println("error:", err)
	os.Exit(1)
}

// runServer offers two queues on the disk.
func runServer(addr, dir string) error {
	mux := http.NewServeMux()
	var queues []*diskqueue.Queue
	for _, name := range []string{"in", "middle"} {
		q, err := diskqueue.Open(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		queues = append(queues, q)
		mux.Handle("/"+name+"/", http.StripPrefix("/"+name, New(q, testLease)))
	}
	mux.HandleFunc("GET /left", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, queues[0].Len()+queues[1].Len())
	})
	return http.ListenAndServe(addr, mux)
}

// runWorker runs the whole pipeline, and starts it again when it fails.
func runWorker(addr string) error {
	in, middle := NewClient("http://"+addr+"/in", testLease), NewClient("http://"+addr+"/middle", testLease)
	for {
		p := pipe.New(glow.StopGracetime(time.Second))
		numbers, bad := pipe.Decode(pipe.Consume(p, in, pipe.MaxInFlight(20)), pipe.JSON[int]())
		bad.Redeliver(nil)
		halves := numbers.Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
			time.Sleep(time.Millisecond)
			emit(n)
			emit(-n)
			return nil
		}, pipe.Key("split"), pipe.Replicas(4))
		saved, bad := pipe.Through(halves, middle, pipe.JSON[int](), pipe.MaxInFlight(20))
		bad.Redeliver(nil)
		pipe.TryCapture(saved, func(ctx context.Context, n int) error {
			if rand.IntN(20) == 0 {
				return errors.New("try again")
			}
			id, _ := pipe.DeliveryOf(ctx)
			fmt.Printf("stored %s %d\n", id, n)
			return nil
		}, pipe.Replicas(4)).Redeliver(nil)
		if err := p.Run(context.Background()); err != nil {
			time.Sleep(20 * time.Millisecond) // the server is down
		}
	}
}

type process struct {
	*exec.Cmd
	out *output
}

// output collects what a process writes.
type output struct {
	mu  sync.Mutex
	all strings.Builder
}

func (o *output) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.all.Write(b)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.all.String()
}

func startProcess(t *testing.T, mode, addr, dir string, env ...string) *process {
	t.Helper()
	p := &process{exec.Command(os.Args[0]), &output{}}
	p.Env = append(os.Environ(), childMode+"="+mode, childAddr+"="+addr, childDir+"="+dir)
	p.Env = append(p.Env, env...)
	p.Stdout, p.Stderr = p.out, p.out
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *process) kill() {
	_ = p.Process.Kill()
	_ = p.Wait()
}

// TestKillProcesses kills workers and the server while they process messages, and checks that nothing is lost:
//
//	go test ./internal/queueserver -run TestKillProcesses -kills 300
func TestKillProcesses(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	dir := t.TempDir()

	server := startProcess(t, "server", addr, dir)
	defer func() { server.kill() }()
	var workers []*process
	var outputs []*output
	add := func() *process {
		w := startProcess(t, "worker", addr, dir)
		outputs = append(outputs, w.out)
		return w
	}
	for range 3 {
		workers = append(workers, add())
	}
	defer func() {
		for _, w := range workers {
			w.kill()
		}
	}()

	// Publish until all processes were killed
	client := NewClient("http://"+addr+"/in", testLease)
	stop, published := make(chan struct{}), make(chan []string, 1)
	go func() {
		var ids []string
		defer func() { published <- ids }()
		for n := 1; ; n += 10 {
			var group []pipe.Message
			for i := range 10 {
				group = append(group, pipe.Message{ID: fmt.Sprintf("m%d", n+i), Body: fmt.Append(nil, n+i)})
			}
			// The same messages again, until the server has them for sure
			for client.Publish(context.Background(), group...) != nil {
				time.Sleep(5 * time.Millisecond)
			}
			for _, m := range group {
				ids = append(ids, m.ID)
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	for i := range *kills {
		time.Sleep(time.Duration(50+rand.IntN(100)) * time.Millisecond)
		if i%5 == 4 {
			server.kill()
			server = startProcess(t, "server", addr, dir)
			continue
		}
		k := rand.IntN(len(workers))
		workers[k].kill()
		workers[k] = add()
	}
	close(stop)
	ids := <-published

	deadline := time.Now().Add(60 * time.Second)
	for left := ""; left != "0"; time.Sleep(20 * time.Millisecond) {
		if resp, err := http.Get("http://" + addr + "/left"); err == nil {
			var b strings.Builder
			_ = resp.Write(&b)
			_ = resp.Body.Close()
			left = b.String()[strings.LastIndex(b.String(), "\n")+1:]
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s messages are left\n%s", left, server.out)
		}
	}

	stored := make(map[string]int)
	for _, o := range outputs {
		for line := range strings.Lines(o.String()) {
			var id string
			var n int
			if _, err := fmt.Sscanf(line, "stored %s %d\n", &id, &n); err != nil {
				t.Fatalf("worker says %q", line)
			}
			stored[id]++
		}
	}
	lost, again := 0, 0
	for _, id := range ids {
		for _, part := range []string{"/split.0", "/split.1"} {
			switch n := stored[id+part]; {
			case n == 0:
				lost++
			case n > 1:
				again++
			}
		}
	}
	if lost > 0 {
		t.Errorf("%d of %d items are lost", lost, 2*len(ids))
	}
	t.Logf("%d items stored, %d of them more than once", 2*len(ids), again)
}
