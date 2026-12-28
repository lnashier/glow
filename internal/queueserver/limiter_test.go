//go:build darwin || linux || windows

package queueserver

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/limitertest"
)

func TestLimiter(t *testing.T) {
	const n, per = 20, 500 * time.Millisecond
	limitertest.Run(t, n, per, func(t *testing.T) func() pipe.Limiter {
		server := httptest.NewServer(NewLimitServer(n, per))
		t.Cleanup(server.Close)
		return func() pipe.Limiter { return NewLimitClient(server.URL) }
	})
}

const callsOfProcess = 60

// runCaller makes calls that share a limit with other processes.
func runCaller(addr string) error {
	p := pipe.New()
	ok, failed := pipe.TryMap(pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
		for n := range callsOfProcess {
			emit(n)
		}
		return nil
	}), func(_ context.Context, n int, emit pipe.Emit[int]) error {
		fmt.Println("call", time.Now().UnixNano())
		emit(n)
		return nil
	}, pipe.RateLimiter(NewLimitClient("http://"+addr)), pipe.Replicas(4))
	count := ok.Count()
	failed.Capture(func(_ context.Context, f pipe.Failed[int]) error {
		return fmt.Errorf("item has failed: %w", f.Err)
	})
	if err := p.Run(context.Background()); err != nil {
		return err
	}
	fmt.Println("done", count.Value())
	return nil
}

// Several processes stay within one limit together. The limiter is down for a while, and no item fails because of that.
func TestLimitOfProcesses(t *testing.T) {
	const n, per = 20, 500 * time.Millisecond
	limit := NewLimitServer(n, per)
	server := httptest.NewServer(limit)
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")

	var all []*process
	for range 3 {
		all = append(all, startProcess(t, "caller", addr, ""))
	}
	time.Sleep(500 * time.Millisecond)
	limit.SetDown(true)
	time.Sleep(300 * time.Millisecond)
	limit.SetDown(false)

	var times []time.Time
	for _, p := range all {
		if err := p.Wait(); err != nil {
			t.Fatalf("%v\n%s", err, p.out)
		}
		if !strings.Contains(p.out.String(), fmt.Sprintf("done %d\n", callsOfProcess)) {
			t.Errorf("process says %s", p.out)
		}
		for line := range strings.Lines(p.out.String()) {
			var at int64
			if _, err := fmt.Sscanf(line, "call %d\n", &at); err == nil {
				times = append(times, time.Unix(0, at))
			}
		}
	}
	if len(times) != 3*callsOfProcess {
		t.Errorf("got %d calls, want %d", len(times), 3*callsOfProcess)
	}
	limitertest.Check(t, times, n, per)
}
