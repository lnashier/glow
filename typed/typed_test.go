package typed_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/typed"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, net *glow.Network) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := net.Start(ctx)
	if ctx.Err() != nil {
		t.Fatal("network did not finish in time")
	}
	return err
}

func emitAll[T any](data ...T) func(context.Context, typed.Emit[T]) error {
	return func(_ context.Context, emit typed.Emit[T]) error {
		for _, d := range data {
			if !emit(d) {
				return errors.New("told to stop")
			}
		}
		return nil
	}
}

func TestLine(t *testing.T) {
	net := glow.New()
	lines, err := typed.AddSource(net, "lines", emitAll("a bb", "", "ccc"))
	must(t, err)
	words, err := typed.AddNode(net, "words", func(_ context.Context, line string, emit typed.Emit[string]) error {
		for word := range strings.FieldsSeq(line) {
			emit(word)
		}
		return nil
	})
	must(t, err)
	lens, err := typed.AddFunc(net, "lens", func(_ context.Context, word string) (int, error) {
		return len(word), nil
	})
	must(t, err)
	var got []int
	store, err := typed.AddSink(net, "store", func(_ context.Context, n int) error {
		got = append(got, n)
		return nil
	})
	must(t, err)
	must(t, typed.Connect(net, lines, words))
	must(t, typed.Connect(net, words, lens, glow.Size(10)))
	must(t, typed.Connect(net, lens, store))

	must(t, start(t, net))
	if want := []int{1, 2, 3}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if words.Key() != "words" {
		t.Errorf("Key() = %q", words.Key())
	}
}

func TestDistributor(t *testing.T) {
	net := glow.New()
	source, err := typed.AddSource(net, "source", emitAll(make([]int, 100)...), glow.Distributor())
	must(t, err)
	var count atomic.Int64
	for i := range 4 {
		sink, err := typed.AddSink(net, fmt.Sprintf("sink%d", i), func(context.Context, int) error {
			count.Add(1)
			return nil
		})
		must(t, err)
		must(t, typed.Connect(net, source, sink))
	}
	must(t, start(t, net))
	if got := count.Load(); got != 100 {
		t.Errorf("received %d data points, want 100", got)
	}
}

func TestErrors(t *testing.T) {
	net := glow.New()
	pass := func(_ context.Context, n int) (int, error) { return n, nil }
	node, err := typed.AddFunc(net, "node", pass)
	must(t, err)

	if _, err = typed.AddFunc(net, "node", pass); !errors.Is(err, glow.ErrNodeAlreadyExists) {
		t.Errorf("same key: %v", err)
	}
	if _, err = typed.AddFunc(net, "", pass); !errors.Is(err, glow.ErrBadNodeKey) {
		t.Errorf("no key: %v", err)
	}
	// key given in options is not used
	other, err := typed.AddFunc(net, "other", pass, glow.Key("node"))
	if err != nil || other.Key() != "other" {
		t.Errorf("key in options: %q %v", other.Key(), err)
	}

	_, err1 := typed.AddSource[int](net, "x", nil)
	_, err2 := typed.AddNode[int, int](net, "x", nil)
	_, err3 := typed.AddFunc[int, int](net, "x", nil)
	_, err4 := typed.AddSink[int](net, "x", nil)
	for i, err := range []error{err1, err2, err3, err4} {
		if !errors.Is(err, glow.ErrNodeFunctionMissing) {
			t.Errorf("no function %d: %v", i, err)
		}
	}

	// same key in another network could have another type
	net2 := glow.New()
	foreign, err := typed.AddFunc(net2, "other", pass)
	must(t, err)
	if err = typed.Connect(net, node, foreign); !errors.Is(err, glow.ErrNodeNotFound) {
		t.Errorf("another network: %v", err)
	}

	errNode := errors.New("node failed")
	net3 := glow.New()
	source, err := typed.AddSource(net3, "source", emitAll(1))
	must(t, err)
	fails, err := typed.AddFunc(net3, "fails", func(context.Context, int) (int, error) { return 0, errNode })
	must(t, err)
	sink, err := typed.AddSink(net3, "sink", func(context.Context, int) error {
		t.Error("data received from a failed node")
		return nil
	})
	must(t, err)
	must(t, typed.Connect(net3, source, fails))
	must(t, typed.Connect(net3, fails, sink))
	if err = start(t, net3); !errors.Is(err, errNode) {
		t.Errorf("Start: %v, want %v", err, errNode)
	}
}

func TestUntypedSender(t *testing.T) {
	for _, tt := range []struct {
		data any
		want string // part of the error
	}{
		{data: "text"},
		{data: 42, want: "sink: unexpected data type: received int, want string"},
		{data: nil, want: "sink: unexpected data type: received <nil>, want string"},
	} {
		net := glow.New()
		_, err := net.AddNode(glow.Key("raw"), glow.EmitFunc(func(_ context.Context, _ any, emit func(any)) error {
			emit(tt.data)
			return nil
		}))
		must(t, err)
		sink, err := typed.AddSink(net, "sink", func(context.Context, string) error { return nil })
		must(t, err)
		must(t, net.AddLink("raw", sink.Key()))

		err = start(t, net)
		if tt.want == "" {
			must(t, err)
		} else if !errors.Is(err, typed.ErrType) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%v: Start: %v, want %q", tt.data, err, tt.want)
		}
	}
}

func TestNilInterface(t *testing.T) {
	net := glow.New()
	source, err := typed.AddSource(net, "source", emitAll[fmt.Stringer](nil, time.Second))
	must(t, err)
	var got []fmt.Stringer
	sink, err := typed.AddSink(net, "sink", func(_ context.Context, s fmt.Stringer) error {
		got = append(got, s)
		return nil
	})
	must(t, err)
	must(t, typed.Connect(net, source, sink))
	must(t, start(t, net))
	if len(got) != 2 || got[0] != nil || got[1] != time.Second {
		t.Errorf("got %v", got)
	}
}

// A source can rely on emit alone to find out that it should stop, and nothing it emitted is lost.
func TestEmitStops(t *testing.T) {
	net := glow.New(glow.StopGracetime(5 * time.Second))
	emitted, received := 0, 0
	source, err := typed.AddSource(net, "source", func(_ context.Context, emit typed.Emit[int]) error {
		for {
			emitted++
			if !emit(emitted) {
				return nil
			}
		}
	})
	must(t, err)
	enough := make(chan struct{})
	sink, err := typed.AddSink(net, "sink", func(context.Context, int) error {
		if received++; received == 10 {
			close(enough)
		}
		return nil
	})
	must(t, err)
	must(t, typed.Connect(net, source, sink))

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-enough
		_ = net.Stop()
	}()
	begin := time.Now()
	must(t, start(t, net))
	<-stopped
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("stopping took %s", took)
	}
	if emitted != received {
		t.Errorf("emitted %d, received %d", emitted, received)
	}
}

// Wrong connections must be rejected by the compiler.
func TestWrongConnectionsDoNotCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the compiler")
	}
	const program = `package main

import (
	"context"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/typed"
)

func main() {
	net := glow.New()
	source, _ := typed.AddSource(net, "source", func(context.Context, typed.Emit[string]) error { return nil })
	node, _ := typed.AddFunc(net, "node", func(context.Context, string) (int, error) { return 0, nil })
	sink, _ := typed.AddSink(net, "sink", func(context.Context, int) error { return nil })
	_, _, _ = source, node, sink
	%s
}
`
	for _, tt := range []struct {
		line string
		ok   bool
	}{
		{line: "typed.Connect(net, source, node); typed.Connect(net, node, sink)", ok: true},
		{line: "typed.Connect(net, source, sink)"},
		{line: "typed.Connect(net, node, node)"},
		{line: "typed.Connect(net, sink, node)"},
		{line: "typed.Connect(net, node, source)"},
	} {
		t.Run(tt.line, func(t *testing.T) {
			t.Parallel()
			// overlay makes the program a part of the module, without writing to it
			dir := t.TempDir()
			file, overlay := filepath.Join(dir, "main.go"), filepath.Join(dir, "overlay.json")
			must(t, os.WriteFile(file, fmt.Appendf(nil, program, tt.line), 0o600))
			wd, err := os.Getwd()
			must(t, err)
			data, err := json.Marshal(map[string]map[string]string{
				"Replace": {filepath.Join(wd, "program", "main.go"): file},
			})
			must(t, err)
			must(t, os.WriteFile(overlay, data, 0o600))
			out, err := exec.Command("go", "build", "-overlay", overlay, "-o", os.DevNull, "./program").CombinedOutput()
			if tt.ok && err != nil {
				t.Errorf("does not compile: %v\n%s", err, out)
			}
			if !tt.ok && (err == nil || !strings.Contains(string(out), "in call to typed.Connect")) {
				t.Errorf("want a type error, got %v\n%s", err, out)
			}
		})
	}
}
