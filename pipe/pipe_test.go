package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

func numbers(n int) func(context.Context, pipe.Emit[int]) error {
	return func(_ context.Context, emit pipe.Emit[int]) error {
		for i := range n {
			emit(i)
		}
		return nil
	}
}

func isEven(n int) bool { return n%2 == 0 }

func toText(_ context.Context, n int, emit pipe.Emit[string]) error {
	emit(fmt.Sprint(n))
	return nil
}

func run(t *testing.T, p *pipe.Pipeline) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := p.Run(ctx)
	if ctx.Err() != nil {
		t.Fatal("pipeline did not finish in time")
	}
	return err
}

func mustRun(t *testing.T, p *pipe.Pipeline) {
	t.Helper()
	if err := run(t, p); err != nil {
		t.Fatal(err)
	}
}

// checkOnce verifies that every number below n is there exactly once.
func checkOnce(t *testing.T, name string, got []int, n int) {
	t.Helper()
	got = slices.Sorted(slices.Values(got))
	want := make([]int, n)
	for i := range want {
		want[i] = i
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %v, want every number below %d once", name, got, n)
	}
}

func TestChain(t *testing.T) {
	p := pipe.New()
	peeked := 0
	texts := pipe.Read(p, numbers(10)).
		Filter(isEven).
		Peek(func(int) { peeked++ }).
		Map(func(ctx context.Context, n int, emit pipe.Emit[string]) error {
			emit(fmt.Sprint(n))
			emit("-")
			return nil
		}).
		Collect()
	if texts.Value() != nil {
		t.Error("result is available before the run")
	}

	// every run starts fresh
	var first []string
	for range 2 {
		peeked = 0
		mustRun(t, p)
		if want := []string{"0", "-", "2", "-", "4", "-", "6", "-", "8", "-"}; !slices.Equal(texts.Value(), want) {
			t.Errorf("got %v, want %v", texts.Value(), want)
		}
		if peeked != 5 {
			t.Errorf("peeked %d times, want 5", peeked)
		}
		if first == nil {
			first = texts.Value()
			first[0] = "changed" // must not affect the next run
		}
	}
	if p.Uptime() <= 0 {
		t.Error("no uptime")
	}
}

func TestBranch(t *testing.T) {
	p := pipe.New()
	nums := pipe.Read(p, numbers(100))
	all := nums.Count()
	even := nums.Filter(isEven).Count()
	var captured atomic.Int64
	nums.Capture(func(context.Context, int) error {
		captured.Add(1)
		return nil
	})
	mustRun(t, p)
	if all.Value() != 100 || even.Value() != 50 || captured.Load() != 100 {
		t.Errorf("all %d, even %d, captured %d", all.Value(), even.Value(), captured.Load())
	}
}

// Replicas always share the data, no matter how steps around them are set up.
func TestReplicasShareData(t *testing.T) {
	for _, upstream := range []int{1, 3} {
		for _, branch := range []bool{false, true} {
			for _, downstream := range []int{1, 2} {
				t.Run(fmt.Sprintf("upstream=%d branch=%v downstream=%d", upstream, branch, downstream), func(t *testing.T) {
					p := pipe.New()
					same := func(int) bool { return true }
					nums := pipe.Read(p, numbers(60)).Filter(same, pipe.Replicas(upstream))
					shared := nums.
						Filter(same, pipe.Replicas(4)).
						Filter(same, pipe.Replicas(downstream)).
						Collect()
					var other, other2 *pipe.Result[[]int]
					if branch {
						other = nums.Collect()
						other2 = nums.Filter(same, pipe.Replicas(2)).Collect()
					}
					mustRun(t, p)
					checkOnce(t, "shared", shared.Value(), 60)
					if branch {
						checkOnce(t, "other", other.Value(), 60)
						checkOnce(t, "other2", other2.Value(), 60)
					}
				})
			}
		}
	}
}

// Step runs as many functions at a time as it has replicas, even if more upstream replicas send data.
func TestConcurrencyLimit(t *testing.T) {
	for _, replicas := range []int{1, 3} {
		var now, most atomic.Int64
		p := pipe.New()
		count := pipe.Read(p, numbers(60)).
			Filter(func(int) bool { return true }, pipe.Replicas(6)).
			Peek(func(int) {
				n := now.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				time.Sleep(time.Millisecond)
				now.Add(-1)
			}, pipe.Replicas(replicas)).
			Count()
		mustRun(t, p)
		if count.Value() != 60 {
			t.Errorf("counted %d, want 60", count.Value())
		}
		if got := most.Load(); got != int64(replicas) {
			t.Errorf("%d functions at a time, want %d", got, replicas)
		}
	}
}

func TestReadReplicas(t *testing.T) {
	p := pipe.New()
	count := pipe.Read(p, numbers(10), pipe.Replicas(3)).Count()
	mustRun(t, p)
	if count.Value() != 30 {
		t.Errorf("counted %d, want 30", count.Value())
	}
}

func TestMerge(t *testing.T) {
	p := pipe.New()
	nums := pipe.Read(p, numbers(50))
	even := nums.Filter(isEven)
	odd := nums.Filter(func(n int) bool { return !isEven(n) })
	merged := pipe.Merge(even, odd).Collect()
	shared := pipe.Merge(even, odd).Filter(func(int) bool { return true }, pipe.Replicas(3)).Collect()
	mustRun(t, p)
	checkOnce(t, "merged", merged.Value(), 50)
	checkOnce(t, "shared", shared.Value(), 50)

	// data of each stream stays in order
	for _, rest := range []int{0, 1} {
		part := slices.DeleteFunc(slices.Clone(merged.Value()), func(n int) bool { return n%2 != rest })
		if !slices.IsSorted(part) {
			t.Errorf("out of order: %v", part)
		}
	}
}

func TestBuildErrors(t *testing.T) {
	tests := []struct {
		name  string
		build func(*pipe.Pipeline)
		want  error
		text  string
	}{
		{"empty", func(*pipe.Pipeline) {}, glow.ErrEmptyNetwork, ""},
		{"unused", func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Filter(isEven) }, pipe.ErrUnusedStream, "step2-filter"},
		{"replicas", func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Count(pipe.Replicas(0)) }, pipe.ErrBadReplicas, "step2-count"},
		{"same key", func(p *pipe.Pipeline) { pipe.Read(p, numbers(1), pipe.Key("x")).Count(pipe.Key("x")) }, glow.ErrNodeAlreadyExists, "x: "},
		{"merge twice", func(p *pipe.Pipeline) { s := pipe.Read(p, numbers(1)); pipe.Merge(s, s).Count() }, glow.ErrLinkAlreadyExists, "step2-merge"},
		{"other pipeline", func(p *pipe.Pipeline) {
			pipe.Merge(pipe.Read(p, numbers(1)), pipe.Read(pipe.New(), numbers(1))).Count()
		}, pipe.ErrOtherPipeline, "step2-merge"},
		{"no read", func(p *pipe.Pipeline) { pipe.Read[int](p, nil).Count() }, glow.ErrNodeFunctionMissing, "step1-read"},
		{"no map", func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Map[int](nil).Count() }, glow.ErrNodeFunctionMissing, "step2-map"},
		{"no filter", func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Filter(nil).Count() }, glow.ErrNodeFunctionMissing, "step2-filter"},
		{"no peek", func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Peek(nil).Count() }, glow.ErrNodeFunctionMissing, "step2-peek"},
		{"no capture", func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Capture(nil) }, glow.ErrNodeFunctionMissing, "step2-capture"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := pipe.New()
			tt.build(p)
			for range 2 {
				if err := run(t, p); !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.text) {
					t.Errorf("Run: %v, want %v with %q", err, tt.want, tt.text)
				}
			}
		})
	}
}

func TestAddAfterRun(t *testing.T) {
	p := pipe.New()
	nums := pipe.Read(p, numbers(1))
	nums.Count()
	mustRun(t, p)
	nums.Count()
	if err := run(t, p); !errors.Is(err, pipe.ErrAlreadyBuilt) {
		t.Errorf("Run: %v, want %v", err, pipe.ErrAlreadyBuilt)
	}
}

func TestStepError(t *testing.T) {
	errStep := errors.New("step failed")
	p := pipe.New()
	fail := true
	count := pipe.Read(p, numbers(10)).
		Map(func(_ context.Context, n int, emit pipe.Emit[int]) error {
			if fail && n == 5 {
				return errStep
			}
			emit(n)
			return nil
		}, pipe.Key("double")).
		Count()
	if err := run(t, p); !errors.Is(err, errStep) || !strings.Contains(err.Error(), "double: ") {
		t.Errorf("Run: %v, want %v from double", err, errStep)
	}
	if count.Value() != 0 {
		t.Errorf("result of a failed run is %d", count.Value())
	}

	fail = false
	mustRun(t, p)
	if count.Value() != 10 {
		t.Errorf("counted %d, want 10", count.Value())
	}

	fail = true
	if err := run(t, p); err == nil || count.Value() != 0 {
		t.Errorf("err %v, old result %d is still there", err, count.Value())
	}
}

func TestReadError(t *testing.T) {
	errRead := errors.New("read failed")
	p := pipe.New()
	pipe.Read(p, func(context.Context, pipe.Emit[int]) error { return errRead }).Count()
	if err := run(t, p); !errors.Is(err, errRead) || !strings.Contains(err.Error(), "step1-read: ") {
		t.Errorf("Run: %v", err)
	}
}

func TestCanceled(t *testing.T) {
	p := pipe.New()
	count := pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
		for emit(1) {
		}
		return nil
	}).Map(toText, pipe.Replicas(3)).Count()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Run: %v, want %v", err, context.DeadlineExceeded)
	}
	if count.Value() != 0 {
		t.Error("partial result is available after a canceled run")
	}
}

// With a grace period, everything that was read goes through the whole pipeline.
func TestStop(t *testing.T) {
	p := pipe.New(glow.StopGracetime(5 * time.Second))
	read := 0
	enough := make(chan struct{})
	var once sync.Once
	count := pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
		for {
			read++
			if !emit(read) {
				return nil
			}
		}
	}).
		Map(toText, pipe.Replicas(4)).
		Peek(func(s string) {
			if len(s) > 2 {
				once.Do(func() { close(enough) })
			}
		}).
		Count()

	stopped := make(chan error, 1)
	go func() {
		<-enough
		stopped <- p.Stop()
	}()
	mustRun(t, p)
	if err := <-stopped; err != nil {
		t.Error(err)
	}
	if count.Value() != read {
		t.Errorf("counted %d, want all %d", count.Value(), read)
	}
}

func TestDraw(t *testing.T) {
	p := pipe.New()
	pipe.Read(p, numbers(1), pipe.Key("numbers")).Map(toText, pipe.Key("text"), pipe.Replicas(2)).Count()
	name := filepath.Join(t.TempDir(), "bin", "pipe.gv")
	if err := p.Draw(name); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"numbers" -> "text-r1"`, `"numbers" -> "text-r2"`, `"text-r2" -> "step3-count"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("%s is missing", want)
		}
	}
	mustRun(t, p)
}
