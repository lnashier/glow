//go:build darwin || linux || windows

package diskqueue

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
)

var kills = flag.Int("kills", 200, "how many times TestKill kills a process")

// The test runs itself as another process, which does what these variables say.
const (
	childMode = "DISKQUEUE_TEST_CHILD"
	childDir  = "DISKQUEUE_TEST_DIR"
	childRun  = "DISKQUEUE_TEST_RUN"
)

func TestMain(m *testing.M) {
	switch os.Getenv(childMode) {
	case "":
		os.Exit(m.Run())
	case "kill":
		childOfKill()
	case "poison":
		childOfPoison()
	}
}

func child(t *testing.T, mode, dir string, run int) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), childMode+"="+mode, childDir+"="+dir, childRun+"="+strconv.Itoa(run))
	out := &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, out
}

func fail(err error) {
	fmt.Println("error:", err)
	os.Exit(1)
}

// TestKill kills a process that uses the queue at random moments, again and again. To do it more often:
//
//	go test ./pipe/diskqueue -run TestKill -kills 1000
func TestKill(t *testing.T) {
	const queues = 8
	n := *kills
	if testing.Short() {
		n = 40
	}
	for i := range queues {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			testKill(t, n/queues)
		})
	}
}

func testKill(t *testing.T, n int) {
	dir := t.TempDir()
	stored, working, acked := make(map[string]bool), make(map[string]bool), make(map[string]bool)
	for run := range n {
		cmd, out := child(t, "kill", dir, run)
		time.Sleep(time.Duration(10+rand.IntN(80)) * time.Millisecond)
		_ = cmd.Process.Kill()
		if err := cmd.Wait(); err == nil || strings.Contains(out.String(), "error:") {
			t.Fatalf("run %d: %v\n%s", run, err, out)
		}
		for line := range strings.Lines(out.String()) {
			what, id, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
			switch what {
			case "stored":
				stored[id] = true
			case "working":
				if acked[id] {
					t.Errorf("run %d: %s was acknowledged, but delivered again", run, id)
				}
				working[id] = true
			case "acked":
				acked[id] = true
			default:
				t.Fatalf("run %d: %s", run, out)
			}
		}
	}

	q := mustOpen(t, dir)
	left := drain(t, q)
	lost := 0
	for id := range stored {
		if !working[id] && left[id] == 0 {
			lost++
		}
	}
	for id := range left {
		if acked[id] {
			t.Errorf("%s was acknowledged, but is still there", id)
		}
	}
	if lost > 0 || len(stored) == 0 || len(acked) == 0 {
		t.Errorf("%d of %d messages are lost, %d were acknowledged", lost, len(stored), len(acked))
	}
	t.Logf("%d messages stored, %d acknowledged, %d left at the end", len(stored), len(acked), len(left))
}

func childOfKill() {
	// Small files, so that the process is often killed while it cleans up
	q, err := Open(os.Getenv(childDir), segmentSize(4000), MaxBytes(200_000))
	if err != nil {
		fail(err)
	}
	for i := range 4 {
		go func() {
			for n := 0; ; n++ {
				var group []pipe.Message
				for j := range 1 + rand.IntN(5) {
					group = append(group, message(0, rand.IntN(300)))
					group[j].ID = fmt.Sprintf("r%s-%d-%d-%d", os.Getenv(childRun), i, n, j)
				}
				switch err := q.Publish(ctx, group...); {
				case errors.Is(err, pipe.ErrQueueFull):
					time.Sleep(time.Millisecond)
				case err != nil:
					fail(err)
				default:
					for _, m := range group {
						fmt.Println("stored " + m.ID)
					}
				}
			}
		}()
	}
	err = q.Receive(ctx, func(d delivery) bool {
		switch rand.IntN(20) {
		case 0:
			_ = d.Release(ctx, pipe.Redelivery{})
		case 1:
			// It stays in progress
		default:
			fmt.Println("working " + d.ID)
			if err := d.Ack(ctx); err != nil {
				fail(err)
			}
			fmt.Println("acked " + d.ID)
		}
		return true
	})
	fail(err)
}

// A message that crashes the process every time is set aside, and the others are not lost.
func TestPoison(t *testing.T) {
	dir := t.TempDir()
	q := mustOpen(t, dir)
	for i := range 20 {
		publish(t, q, message(i, 10))
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for run := 0; ; run++ {
		cmd, out := child(t, "poison", dir, run)
		err := cmd.Wait()
		all.WriteString(out.String())
		if err == nil {
			break
		}
		if cmd.ProcessState.ExitCode() != 3 || run > 10 {
			t.Fatalf("run %d: %v\n%s", run, err, out)
		}
	}
	for i := range 20 {
		done, exhausted := fmt.Sprintf("done m%d\n", i), fmt.Sprintf("exhausted m%d after 4\n", i)
		wantExhausted := i == 7
		if i == 8 {
			// It was waiting to be accepted during each crash, so it may count as well
			wantExhausted = strings.Contains(all.String(), exhausted)
		}
		if strings.Contains(all.String(), done) == wantExhausted || strings.Contains(all.String(), exhausted) != wantExhausted {
			t.Errorf("m%d should be exhausted: %v\n%s", i, wantExhausted, &all)
		}
	}
}

func childOfPoison() {
	q, err := Open(os.Getenv(childDir))
	if err != nil {
		fail(err)
	}
	p := pipe.New()
	fresh, exhausted := pipe.MaxDeliveries(pipe.Consume(p, q, pipe.MaxInFlight(1)), 3)
	var mu sync.Mutex
	stop := func() {
		mu.Lock()
		defer mu.Unlock()
		if q.Len() == 1 { // this one
			go func() { _ = p.Stop() }()
		}
	}
	fresh.Capture(func(_ context.Context, m pipe.Message) error {
		if m.ID == "m7" {
			os.Exit(3)
		}
		fmt.Println("done " + m.ID)
		stop()
		return nil
	})
	exhausted.Capture(func(_ context.Context, f pipe.Failed[pipe.Message]) error {
		fmt.Println("exhausted", f.Item.ID, "after", f.Attempts)
		stop()
		return nil
	})
	if err := p.Run(ctx); err != nil {
		fail(err)
	}
	if err := q.Close(); err != nil {
		fail(err)
	}
	os.Exit(0)
}
