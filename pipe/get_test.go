package pipe_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lnashier/glow/pipe"
)

func TestResultGet(t *testing.T) {
	fail := false
	running := func() {}
	p := pipe.New()
	in := pipe.Read(p, func(context.Context, pipe.Emit[int]) error {
		running()
		if fail {
			return errors.New("no input")
		}
		return nil
	})
	count, all := in.Count(), in.Collect()
	check := func(when string, want bool) {
		if n, ok := count.Get(); n != 0 || ok != want {
			t.Errorf("%s: Count %d, %t, want 0, %t", when, n, ok, want)
		}
		if items, ok := all.Get(); len(items) != 0 || ok != want {
			t.Errorf("%s: Collect %v, %t, want none, %t", when, items, ok, want)
		}
	}
	running = func() { check("while running", false) }

	check("before the run", false)
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	check("after the run", true)
	fail = true
	if err := p.Run(context.Background()); err == nil {
		t.Fatal("Run should fail")
	}
	check("after a failed run", false)
}
