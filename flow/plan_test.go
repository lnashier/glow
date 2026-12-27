package flow_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/flow"
)

func TestPlanRunTwice(t *testing.T) {
	var counts []int
	var collected [][]any
	plan := flow.New().
		Step(flow.StepKey("read"), flow.Read(readN(5))).
		Step(flow.StepKey("count"), flow.Connection("read"),
			flow.Count(func(num int) { counts = append(counts, num) })).
		Step(flow.StepKey("collect"), flow.Connection("read"),
			flow.Collect(func(out []any) { collected = append(collected, out) }, nil))

	for range 2 {
		if err := plan.Run(context.Background()).Error(); err != nil {
			t.Fatal(err)
		}
	}
	if want := []int{5, 5}; !slices.Equal(counts, want) {
		t.Errorf("counts = %v, want %v", counts, want)
	}
	if len(collected) != 2 {
		t.Fatalf("collected %d times, want 2", len(collected))
	}
	for _, got := range collected {
		if want := []any{0, 1, 2, 3, 4}; !slices.Equal(got, want) {
			t.Errorf("collected %v, want %v", got, want)
		}
	}
}

func TestPlanCanceled(t *testing.T) {
	calls, last := 0, 0
	endless := true
	seq := flow.Sequential().
		Read(func(ctx context.Context, emit func(any)) error {
			for i := 0; ctx.Err() == nil && (endless || i < 5); i++ {
				emit(i)
			}
			return nil
		}).
		Count(func(num int) { calls++; last = num })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := seq.Run(ctx).Error(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want %v", err, context.DeadlineExceeded)
	}
	if calls != 0 {
		t.Error("partial count is reported for a canceled run")
	}

	// a new run starts fresh
	endless = false
	if err := seq.Run(context.Background()).Error(); err != nil {
		t.Errorf("err = %v after a complete run", err)
	}
	if calls != 1 || last != 5 {
		t.Errorf("count reported %d times with %d, want once with 5", calls, last)
	}
}

func TestPlanStop(t *testing.T) {
	read, counted := 0, -1
	reading := make(chan struct{})
	seq := flow.Sequential(glow.StopGracetime(5 * time.Second)).
		Read(func(ctx context.Context, emit func(any)) error {
			for ctx.Err() == nil {
				read++
				emit(read)
				if read == 10 {
					close(reading)
				}
			}
			return nil
		}).
		Count(func(num int) { counted = num })

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-reading
		seq.Stop()
	}()
	if err := seq.Run(context.Background()).Error(); err != nil {
		t.Error(err)
	}
	<-stopped
	if counted != read {
		t.Errorf("counted %d, want all %d data points read", counted, read)
	}
}

func TestPlanBuildErrorIsKept(t *testing.T) {
	plan := flow.New().
		Step(flow.StepKey("count"), flow.Count(func(int) {}), flow.Connection("missing"))
	for range 2 {
		if err := plan.Run(context.Background()).Error(); err == nil {
			t.Error("want an error for a connection to an unknown step")
		}
	}
}

func TestPlanRunsAfterFailedDraw(t *testing.T) {
	// a file can't be used as a directory
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	count := 0
	err := flow.Sequential().
		Read(readN(5)).
		Count(func(num int) { count = num }).
		Draw(filepath.Join(file, "network.gv")).
		Run(context.Background()).
		Error()
	if err == nil {
		t.Error("want the draw error")
	}
	if count != 5 {
		t.Errorf("counted %d, want 5", count)
	}
}

func TestPlanDrawCreatesDirectory(t *testing.T) {
	name := filepath.Join(t.TempDir(), "bin", "network.gv")
	if err := flow.Sequential().Read(readN(1)).Count(func(int) {}).Draw(name).Error(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); err != nil {
		t.Error(err)
	}
}
