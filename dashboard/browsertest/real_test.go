package browsertest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/memqueue"
	"github.com/lnashier/glow/typed"
)

// show serves a page of the real thing, and ends the run after the test.
func show(t *testing.T, page http.Handler, run, stop func() error) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/page/", http.StripPrefix("/page", page))
	server := httptest.NewServer(mux)
	done := make(chan error, 1)
	go func() { done <- run() }()
	t.Cleanup(func() {
		server.Close()
		_ = stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return server.URL + "/page/"
}

func every(d time.Duration) func(context.Context, pipe.Emit[int]) error {
	return func(_ context.Context, emit pipe.Emit[int]) error {
		for i := 0; emit(i); i++ {
			time.Sleep(d)
		}
		return nil
	}
}

// The page gets the made up numbers of the other tests under the same names as the real ones.
func TestNames(t *testing.T) {
	names := func(page http.Handler, list string) []string {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest("GET", "/stats", nil))
		var all map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &all); err != nil {
			t.Fatal(err)
		}
		if list == "" {
			return slices.Sorted(maps.Keys(all))
		}
		return slices.Sorted(maps.Keys(all[list].([]any)[0].(map[string]any)))
	}
	p := pipe.New()
	pipe.Read(p, every(time.Second)).Count()
	page := dashboard.Handler("x", p)
	if got, want := names(page, ""), []string{"edges", "kind", "name", "now", "steps", "uptime"}; !slices.Equal(got, want) {
		t.Errorf("page: got %q, want %q", got, want)
	}
	if got, want := names(page, "steps"), slices.Sorted(maps.Keys(step("x", 0, nil, nil))); !slices.Equal(got, want) {
		t.Errorf("step: got %q, want %q", got, want)
	}
	if got, want := names(page, "edges"), []string{"from", "to"}; !slices.Equal(got, want) {
		t.Errorf("edge: got %q, want %q", got, want)
	}
}

// The made up numbers have to be like the ones that a pipeline has.
func TestRealPipeline(t *testing.T) {
	t.Parallel()
	p := pipe.New(glow.StopGracetime(time.Second))
	good, bad := pipe.TryMap(pipe.Read(p, every(5*time.Millisecond), pipe.Key("read"), pipe.Part("first")), func(_ context.Context, n int, emit pipe.Emit[int]) error {
		time.Sleep(20 * time.Millisecond)
		if n%10 == 0 {
			return errors.New("bad")
		}
		emit(n)
		return nil
	}, pipe.Key("slow"))
	bad.Capture(func(context.Context, pipe.Failed[int]) error { return nil }, pipe.Key("reject"))
	saved, unreadable := pipe.Through(good, memqueue.New(), pipe.JSON[int](), pipe.Key("queue"), pipe.Part("second"))
	unreadable.Capture(func(context.Context, pipe.Failed[pipe.Message]) error { return nil }, pipe.Key("unreadable"))
	saved.Capture(func(context.Context, int) error { return nil }, pipe.Key("store"))

	page := open(t, show(t, dashboard.Handler("real", p), func() error { return p.RunParts(context.Background(), "first") }, p.Stop))
	page.text("#name", "real")
	page.text("#slowest", "slow")
	page.see(faded, []string{"queue-receive", "queue-decode", "unreadable", "store"})
	page.see(box("slow")+`.querySelector(".bad").textContent.endsWith(" failed")`, true)
	page.see(`(() => { const r = parseFloat(document.querySelector("#read").textContent); return r > 10 && r < 60 })()`, true)
}

func TestRealNetwork(t *testing.T) {
	t.Parallel()
	m := dashboard.NewMonitor()
	n := glow.New(m.Option())
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	feed, err := typed.AddSource(n, "feed", func(ctx context.Context, emit typed.Emit[int]) error { return every(5*time.Millisecond)(ctx, emit) })
	check(err)
	slow, err := typed.AddFunc(n, "slow", func(_ context.Context, i int) (int, error) {
		time.Sleep(20 * time.Millisecond)
		return i, nil
	})
	check(err)
	end, err := typed.AddSink(n, "end", func(context.Context, int) error { return nil })
	check(err)
	check(typed.Connect(n, feed, slow))
	check(typed.Connect(n, slow, end))

	page := open(t, show(t, m.Handler("real"), func() error { return n.Start(context.Background()) }, n.Stop))
	page.text("#name", "real")
	page.text("#slowest", "slow")
	page.see(`document.querySelectorAll(".label").length`, 2)
	page.see(`(() => { const r = parseFloat(document.querySelector("#read").textContent); return r > 10 && r < 60 })()`, true)
}
