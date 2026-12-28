package pipe_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/pipe"
)

var errOdd = errors.New("odd number")

// evenOnly emits two data points for every number, and then fails if it is odd.
func evenOnly(_ context.Context, n int, emit pipe.Emit[string]) error {
	emit(fmt.Sprint(n))
	emit(fmt.Sprint(n))
	if !isEven(n) {
		return errOdd
	}
	return nil
}

func items[T any](failed []pipe.Failed[T]) []T {
	out := make([]T, len(failed))
	for i, f := range failed {
		out[i] = f.Item
	}
	return out
}

func TestTryMap(t *testing.T) {
	for _, replicas := range []int{1, 4} {
		p := pipe.New()
		texts, bad := pipe.TryMap(pipe.Read(p, numbers(6)), evenOnly, pipe.Replicas(replicas))
		good := texts.Collect()
		failed := bad.Collect()
		for range 2 {
			mustRun(t, p)
			got := slices.Sorted(slices.Values(good.Value()))
			// nothing is sent for the failed ones
			if want := []string{"0", "0", "2", "2", "4", "4"}; !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
			gotFailed := slices.Sorted(slices.Values(items(failed.Value())))
			if want := []int{1, 3, 5}; !slices.Equal(gotFailed, want) {
				t.Errorf("failed %v, want %v", gotFailed, want)
			}
			for _, f := range failed.Value() {
				if !errors.Is(f.Err, errOdd) || f.Attempts != 1 {
					t.Errorf("%d: %v after %d attempts", f.Item, f.Err, f.Attempts)
				}
			}
		}
	}
}

func TestTryCapture(t *testing.T) {
	p := pipe.New()
	var stored []int
	failed := pipe.TryCapture(pipe.Read(p, numbers(6)), func(_ context.Context, n int) error {
		if !isEven(n) {
			return errOdd
		}
		stored = append(stored, n)
		return nil
	}, pipe.Retry(2, nil)).Collect()
	mustRun(t, p)
	if want := []int{0, 2, 4}; !slices.Equal(stored, want) {
		t.Errorf("stored %v, want %v", stored, want)
	}
	if got, want := items(failed.Value()), []int{1, 3, 5}; !slices.Equal(got, want) {
		t.Errorf("failed %v, want %v", got, want)
	}
	for _, f := range failed.Value() {
		if f.Attempts != 3 {
			t.Errorf("%d: %d attempts, want 3", f.Item, f.Attempts)
		}
	}
}

func TestRetry(t *testing.T) {
	errBusy := errors.New("busy")
	// succeeds on the third attempt
	newFunc := func() func(context.Context, int, pipe.Emit[int]) error {
		calls := make(map[int]int)
		return func(_ context.Context, n int, emit pipe.Emit[int]) error {
			calls[n]++
			emit(n)
			if calls[n] < 3 {
				return errBusy
			}
			return nil
		}
	}

	t.Run("enough", func(t *testing.T) {
		p := pipe.New()
		var delays []int
		got := pipe.Read(p, numbers(3)).Map(newFunc(), pipe.Retry(2, func(retry int) time.Duration {
			delays = append(delays, retry)
			return time.Millisecond
		})).Collect()
		mustRun(t, p)
		// failed attempts must not send data
		if want := []int{0, 1, 2}; !slices.Equal(got.Value(), want) {
			t.Errorf("got %v, want %v", got.Value(), want)
		}
		if want := []int{1, 2, 1, 2, 1, 2}; !slices.Equal(delays, want) {
			t.Errorf("delays for %v, want %v", delays, want)
		}
	})
	t.Run("not enough", func(t *testing.T) {
		p := pipe.New()
		pipe.Read(p, numbers(3)).Map(newFunc(), pipe.Retry(1, nil), pipe.Key("api")).Count()
		if err := run(t, p); !errors.Is(err, errBusy) || !strings.Contains(err.Error(), "api: after 2 attempts: ") {
			t.Errorf("Run: %v", err)
		}
	})
	t.Run("capture", func(t *testing.T) {
		p := pipe.New()
		calls := 0
		pipe.Read(p, numbers(1)).Capture(func(context.Context, int) error {
			if calls++; calls < 3 {
				return errBusy
			}
			return nil
		}, pipe.Retry(2, nil))
		mustRun(t, p)
		if calls != 3 {
			t.Errorf("called %d times, want 3", calls)
		}
	})
	t.Run("permanent", func(t *testing.T) {
		p := pipe.New()
		calls := 0
		ok, bad := pipe.TryMap(pipe.Read(p, numbers(1)), func(context.Context, int, pipe.Emit[int]) error {
			calls++
			return fmt.Errorf("wrapped: %w", pipe.Permanent(errBusy))
		}, pipe.Retry(5, nil))
		ok.Count()
		failed := bad.Collect()
		mustRun(t, p)
		if calls != 1 || len(failed.Value()) != 1 || !errors.Is(failed.Value()[0].Err, errBusy) {
			t.Errorf("called %d times, failed %v", calls, failed.Value())
		}
		if pipe.Permanent(nil) != nil {
			t.Error("Permanent(nil) is an error")
		}
	})
	t.Run("leaving", func(t *testing.T) {
		p := pipe.New()
		calls := 0
		ok, bad := pipe.TryMap(pipe.Read(p, numbers(5)), func(_ context.Context, n int, emit pipe.Emit[int]) error {
			if calls++; n == 2 {
				return glow.ErrNodeGoingAway
			}
			emit(n)
			return nil
		}, pipe.Retry(5, nil))
		count, failed := ok.Count(), bad.Count()
		mustRun(t, p)
		if calls != 3 || count.Value() != 2 || failed.Value() != 0 {
			t.Errorf("called %d times, count %d, failed %d", calls, count.Value(), failed.Value())
		}
	})
}

// Data waiting for a retry is not failed when the run ends, and the wait is cut short.
func TestEndWhileRetrying(t *testing.T) {
	errBusy := errors.New("busy")
	hour := func(int) time.Duration { return time.Hour }
	for name, end := range map[string]func(*pipe.Pipeline, context.CancelFunc){
		"stop":   func(p *pipe.Pipeline, _ context.CancelFunc) { _ = p.Stop() },
		"cancel": func(_ *pipe.Pipeline, cancel context.CancelFunc) { cancel() },
	} {
		for _, step := range []string{"map", "capture", "tryMap", "tryCapture"} {
			t.Run(name+" "+step, func(t *testing.T) {
				p := pipe.New()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				var called atomic.Bool
				var failed atomic.Int64
				countFailed := func(context.Context, pipe.Failed[int]) error {
					failed.Add(1)
					return nil
				}
				capture := func(context.Context, int) error {
					called.Store(true)
					return errBusy
				}
				mapper := func(ctx context.Context, n int, _ pipe.Emit[int]) error { return capture(ctx, n) }
				nums := pipe.Read(p, numbers(1))
				switch step {
				case "map":
					nums.Map(mapper, pipe.Retry(1, hour)).Count()
				case "capture":
					nums.Capture(capture, pipe.Retry(1, hour))
				case "tryMap":
					ok, bad := pipe.TryMap(nums, mapper, pipe.Retry(1, hour))
					ok.Count()
					bad.Capture(countFailed)
				case "tryCapture":
					pipe.TryCapture(nums, capture, pipe.Retry(1, hour)).Capture(countFailed)
				}

				done := make(chan error, 1)
				go func() { done <- p.Run(ctx) }()
				for !called.Load() {
					time.Sleep(time.Millisecond)
				}
				end(p, cancel)
				var want error
				if name == "cancel" {
					want = context.Canceled
				}
				if err := <-done; !errors.Is(err, want) || (want == nil && err != nil) {
					t.Errorf("Run: %v, want %v", err, want)
				}
				if failed.Load() != 0 {
					t.Error("unfinished data is reported as failed")
				}
			})
		}
	}
}

func TestRetryErrors(t *testing.T) {
	retry := pipe.Retry(1, nil)
	for name, build := range map[string]func(*pipe.Pipeline){
		"read":    func(p *pipe.Pipeline) { pipe.Read(p, numbers(1), retry).Count() },
		"filter":  func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Filter(isEven, retry).Count() },
		"peek":    func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Peek(func(int) {}, retry).Count() },
		"count":   func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Count(retry) },
		"collect": func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Collect(retry) },
		"map":     func(p *pipe.Pipeline) { pipe.Read(p, numbers(1)).Map(toText, pipe.Retry(-1, nil)).Count() },
	} {
		p := pipe.New()
		build(p)
		if err := run(t, p); !errors.Is(err, pipe.ErrBadOption) {
			t.Errorf("%s: %v, want %v", name, err, pipe.ErrBadOption)
		}
	}
}

func TestTryBuildErrors(t *testing.T) {
	p := pipe.New()
	ok, _ := pipe.TryMap(pipe.Read(p, numbers(1)), toText)
	ok.Count()
	if err := run(t, p); !errors.Is(err, pipe.ErrUnusedStream) || !strings.Contains(err.Error(), "step2-map-failed: ") {
		t.Errorf("unused failed stream: %v", err)
	}

	p = pipe.New()
	ok, bad := pipe.TryMap[int, string](pipe.Read(p, numbers(1)), nil)
	ok.Count()
	bad.Count()
	if err := run(t, p); !errors.Is(err, glow.ErrNodeFunctionMissing) {
		t.Errorf("no function: %v", err)
	}

	p = pipe.New()
	pipe.TryCapture(pipe.Read(p, numbers(1)), nil).Count()
	if err := run(t, p); !errors.Is(err, glow.ErrNodeFunctionMissing) {
		t.Errorf("no function: %v", err)
	}
}

func TestExponential(t *testing.T) {
	const s = time.Second
	delay := pipe.Exponential(s, 5*s)
	for retry, want := range map[int]time.Duration{1: s, 2: 2 * s, 3: 4 * s, 4: 5 * s, 5: 5 * s, 1000: 5 * s} {
		for range 200 {
			if got := delay(retry); got < want/2 || got > want {
				t.Fatalf("retry %d: %s, want between %s and %s", retry, got, want/2, want)
			}
		}
	}
	const most = time.Duration(1<<63 - 1)
	for _, d := range []func(int) time.Duration{pipe.Exponential(s, most), pipe.Exponential(0, s), pipe.Exponential(-s, s), pipe.Exponential(1, 1), pipe.Exponential(2*s, s)} {
		if got := d(200); got < 0 {
			t.Errorf("negative delay %s", got)
		}
	}
}
