package dashboard_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lnashier/glow/dashboard"
	"github.com/lnashier/glow/pipe"
)

func get(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestHandler(t *testing.T) {
	p := pipe.New()
	good, failed := pipe.TryMap(pipe.Read(p, func(_ context.Context, emit pipe.Emit[string]) error {
		emit("secret-1")
		emit("secret-2")
		return nil
	}, pipe.Key("read")), func(_ context.Context, s string, emit pipe.Emit[string]) error {
		return errors.New("bad " + s)
	}, pipe.Key("check"), pipe.Replicas(2))
	good.Count(pipe.Key("good"))
	failed.Count(pipe.Key("bad"))

	mux := http.NewServeMux()
	mux.Handle("/pipeline/", http.StripPrefix("/pipeline", dashboard.Handler("<orders>", p)))
	server := httptest.NewServer(mux)
	defer server.Close()
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	for path, kind := range map[string]string{
		"/pipeline":               "text/html", // it leads to the one with a slash
		"/pipeline/":              "text/html",
		"/pipeline/dashboard.css": "text/css",
		"/pipeline/dashboard.js":  "text/javascript",
		"/pipeline/layout.js":     "text/javascript",
		"/pipeline/stats":         "application/json",
	} {
		resp, body := get(t, server.URL+path)
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), kind) || body == "" {
			t.Errorf("%s: %s, %s, %d bytes", path, resp.Status, resp.Header.Get("Content-Type"), len(body))
		}
		if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: no security policy", path)
		}
		if strings.Contains(body, "secret") || strings.Contains(body, "https://") {
			t.Errorf("%s has data of an item, or needs the internet", path)
		}
	}
	for _, path := range []string{"/pipeline/other", "/pipeline/assets/index.html", "/pipeline/dashboard.go"} {
		if resp, _ := get(t, server.URL+path); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s", path, resp.Status)
		}
	}
	if resp, err := http.Post(server.URL+"/pipeline/stats", "", nil); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("post: %v, %v", resp, err)
	}
}

func TestStats(t *testing.T) {
	p := pipe.New()
	results, failed := pipe.TryMap(pipe.Read(p, func(_ context.Context, emit pipe.Emit[int]) error {
		for i := range 10 {
			emit(i)
		}
		return nil
	}, pipe.Key("read")), func(_ context.Context, n int, emit pipe.Emit[int]) error {
		if n == 3 {
			return errors.New("bad")
		}
		emit(n)
		return nil
	}, pipe.Key("check"), pipe.Replicas(2))
	results.Count(pipe.Key("good"))
	failed.Count(pipe.Key("bad"))

	server := httptest.NewServer(dashboard.Handler("orders", p))
	defer server.Close()
	type step struct {
		Key                       string
		Replicas, In, Out, Failed int
		Idle, Busy                float64
	}
	var got struct {
		Name        string
		Now, Uptime float64
		Steps       []step
		Edges       []pipe.Edge
	}
	read := func() {
		t.Helper()
		_, body := get(t, server.URL+"/stats")
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
	}

	read() // before the first run
	if got.Name != "orders" || len(got.Steps) != 4 || got.Uptime != 0 {
		t.Errorf("before the run: %+v", got)
	}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	read()
	if s := got.Steps[1]; s.Key != "check" || s.Replicas != 2 || s.In != 10 || s.Out != 9 || s.Failed != 1 || s.Idle+s.Busy <= 0 {
		t.Errorf("got %+v", s)
	}
	want := []pipe.Edge{{From: "read", To: "check"}, {From: "check", To: "good"}, {From: "check", To: "bad", Failed: true}}
	if len(got.Edges) != 3 || got.Edges[0] != want[0] || got.Edges[1] != want[1] || got.Edges[2] != want[2] {
		t.Errorf("got %v, want %v", got.Edges, want)
	}
	if got.Uptime <= 0 || got.Now <= 0 {
		t.Errorf("got uptime %v, now %v", got.Uptime, got.Now)
	}
}

func TestLinks(t *testing.T) {
	links := []dashboard.Option{dashboard.Link("first", "http://localhost:8080/pipeline/"), dashboard.Link("<second>", "../other/")}
	want := `"links":[{"name":"first","url":"http://localhost:8080/pipeline/"},{"name":"\u003csecond\u003e","url":"../other/"}]`
	for name, tc := range map[string]struct {
		handler http.Handler
		want    bool
	}{
		"pipeline":      {dashboard.Handler("x", pipe.New(), links...), true},
		"network":       {dashboard.NewMonitor().Handler("x", links...), true},
		"without links": {dashboard.Handler("x", pipe.New()), false},
	} {
		w := httptest.NewRecorder()
		tc.handler.ServeHTTP(w, httptest.NewRequest("GET", "/stats", nil))
		if body := w.Body.String(); strings.Contains(body, want) != tc.want || strings.Contains(body, `"links"`) != tc.want {
			t.Errorf("%s: %s", name, body)
		}
	}
}
